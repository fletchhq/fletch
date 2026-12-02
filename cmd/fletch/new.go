package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const newUsage = `usage:
  fletch new <name> [--dir <path>] [--module <go module path>] [--fletch-path <fletch checkout>]`

var appNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

// newCmd writes a runnable app: `fletch new <name>`.
func newCmd(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("new", stderr)
	dir := fl.String("dir", "", "directory to create (default ./<name>)")
	module := fl.String("module", "", "Go module path (default <name>)")
	fletchPath := fl.String("fletch-path", "", "a local Fletch checkout: replace every Fletch module with it")
	if err := fl.Parse(interspersed(args)); err != nil || fl.NArg() != 1 {
		fmt.Fprintln(stderr, newUsage)
		return 2
	}
	name := fl.Arg(0)
	if !appNameRE.MatchString(name) {
		fmt.Fprintf(stderr, "fletch new: %q is not an app name: use lower-case letters, digits, '-' and '_', starting with a letter\n", name)
		return 2
	}
	if *dir == "" {
		*dir = name
	}
	if *module == "" {
		*module = name
	}
	if strings.ContainsAny(*module, " \t\n\"`\\") {
		fmt.Fprintf(stderr, "fletch new: %q is not a Go module path\n", *module)
		return 2
	}
	if entries, err := os.ReadDir(*dir); err == nil && len(entries) > 0 {
		fmt.Fprintf(stderr, "fletch new: %s exists and is not empty\n", *dir)
		return 1
	}
	files, err := scaffoldFiles(name, *module, *fletchPath)
	if err != nil {
		fmt.Fprintln(stderr, "fletch new:", err)
		return 1
	}
	for _, f := range files {
		p := filepath.Join(*dir, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			fmt.Fprintln(stderr, "fletch new:", err)
			return 1
		}
		if err := os.WriteFile(p, []byte(f.content), 0o644); err != nil {
			fmt.Fprintln(stderr, "fletch new:", err)
			return 1
		}
	}
	if err := writeScaffoldManifest(*dir, newScaffoldManifest(name, *module, *fletchPath)); err != nil {
		fmt.Fprintln(stderr, "fletch new:", err)
		return 1
	}
	fmt.Fprintf(stdout, "created %s (%d files)\n", filepath.ToSlash(*dir), len(files))
	if *fletchPath == "" {
		fmt.Fprintf(stdout, "next: cd %s && go get github.com/fletchhq/fletch@latest && go mod tidy\n", filepath.ToSlash(*dir))
	} else {
		fmt.Fprintf(stdout, "next: cd %s && go test ./... && go run ./cmd/%s\n", filepath.ToSlash(*dir), name)
	}
	return 0
}

type scaffoldFile struct{ path, content string }

func scaffoldFiles(name, module, fletchPath string) ([]scaffoldFile, error) {
	gomod, gosum, err := scaffoldGoMod(module, fletchPath)
	if err != nil {
		return nil, err
	}
	r := strings.NewReplacer("{{name}}", name, "{{module}}", module)
	files := []scaffoldFile{{"go.mod", gomod}}
	if gosum != "" {
		files = append(files, scaffoldFile{"go.sum", gosum})
	}
	for _, t := range scaffoldTemplates {
		files = append(files, scaffoldFile{strings.ReplaceAll(t.path, "{{name}}", name), r.Replace(t.content)})
	}
	return files, nil
}

// scaffoldGoMod writes go.mod. With a local checkout every Fletch module is
// replaced by it, because replace in a dependency's go.mod is ignored, and
// the checkout's requirements and go.sum are copied so the app builds with
// no network.
func scaffoldGoMod(module, fletchPath string) (gomod, gosum string, err error) {
	var b strings.Builder
	fmt.Fprintf(&b, "module %s\n\ngo %s\n", module, scaffoldGoVersion)
	if fletchPath == "" {
		return b.String(), "", nil
	}
	root, err := filepath.Abs(fletchPath)
	if err != nil {
		return "", "", err
	}
	rootMod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", "", fmt.Errorf("--fletch-path %s is not a Fletch checkout: %w", fletchPath, err)
	}
	if moduleAt(root) != "github.com/fletchhq/fletch" {
		return "", "", fmt.Errorf("--fletch-path %s holds module %q, not github.com/fletchhq/fletch", fletchPath, moduleAt(root))
	}
	var requires, replaces []string
	section := ""
	for line := range strings.Lines(string(rootMod)) {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || strings.HasPrefix(line, "//") || strings.HasPrefix(line, "module ") || strings.HasPrefix(line, "go "):
		case line == ")":
			section = ""
		case line == "require (":
			section = "require"
		case line == "replace (":
			section = "replace"
		case strings.HasPrefix(line, "require "):
			requires = append(requires, strings.TrimPrefix(line, "require "))
		case strings.HasPrefix(line, "replace "):
			replaces = append(replaces, strings.TrimPrefix(line, "replace "))
		case section == "require":
			requires = append(requires, line)
		case section == "replace":
			replaces = append(replaces, line)
		}
	}
	have := map[string]bool{}
	for _, r := range requires {
		have[strings.Fields(r)[0]] = true
	}
	for _, m := range []string{"github.com/fletchhq/fletch", "github.com/fletchhq/fletch/testkit"} {
		if !have[m] {
			requires = append(requires, m+" v0.0.0")
		}
	}
	fmt.Fprint(&b, "\nrequire (\n")
	for _, r := range requires {
		fmt.Fprintf(&b, "\t%s\n", r)
	}
	fmt.Fprint(&b, ")\n\nreplace (\n")
	fmt.Fprintf(&b, "\tgithub.com/fletchhq/fletch => %s\n", filepath.ToSlash(root))
	seen := map[string]bool{"github.com/fletchhq/fletch": true}
	for _, r := range replaces {
		f := strings.Fields(r)
		if len(f) != 3 || f[1] != "=>" {
			continue
		}
		target := f[2]
		if strings.HasPrefix(target, "./") || strings.HasPrefix(target, "../") {
			target = filepath.ToSlash(filepath.Join(root, filepath.FromSlash(target)))
		}
		seen[f[0]] = true
		fmt.Fprintf(&b, "\t%s => %s\n", f[0], target)
	}
	if !seen["github.com/fletchhq/fletch/testkit"] {
		if _, err := os.Stat(filepath.Join(root, "testkit", "go.mod")); err == nil {
			fmt.Fprintf(&b, "\tgithub.com/fletchhq/fletch/testkit => %s\n", filepath.ToSlash(filepath.Join(root, "testkit")))
		}
	}
	fmt.Fprint(&b, ")\n")
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", "", err
	}
	return b.String(), string(sum), nil
}

const scaffoldGoVersion = "1.27"

var scaffoldTemplates = []scaffoldFile{
	{".gitignore", `.fletch/bin/
.fletch/cache/
.crest/bin/
.crest/cache/
*.db
*.db-shm
*.db-wal
data/uploads/
`},
	{"fletch.plugins.go", `//go:build fletchbuild

package main

import (
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/icon"
)

func main() {
	fletchbuild.Main(fletchbuild.Elements(icon.Element()))
}
`},
	{"cmd/{{name}}/main.go", `// Command {{name}} runs the app: serve (the default), migrate, work,
// routes, and the commands in app/commands. Run it with help for a list.
package main

import (
	"context"

	"{{module}}/app"
)

func main() { app.New().Main(context.Background()) }
`},
	{"app/app.go", `// Package app wires the {{name}} app.
package app

import (
	"net/http"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"

	"{{module}}/app/commands"
	"{{module}}/app/pages"
)

// New builds the app. Options come after the app's own, so a test or main can
// replace a provider.
func New(opts ...fletch.Option) *fletch.App {
	return fletch.New(append([]fletch.Option{
		fletch.WithRoutes(Routes),
		fletch.WithCommands(commands.All()...),
	}, opts...)...)
}

// Routes registers the app's routes.
func Routes(r *router.Router) {
	r.Handle(http.MethodGet, "/", http.HandlerFunc(home))
}

func home(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := (&pages.Home{Name: "{{name}}"}).Render(r.Context(), w); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}
`},
	{"app/app_test.go", `package app_test

import (
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/testkit"

	"{{module}}/app"
)

func TestHome(t *testing.T) {
	tk := testkit.NewFor(t, func(d testkit.Deps) (*fletch.App, error) {
		return app.New(d.Options()...), nil
	})
	body := tk.Get("/").RequireStatus(200).Text()
	if !strings.Contains(body, "Welcome to {{name}}") {
		t.Fatalf("home page = %q", body)
	}
}
`},
	{"app/commands/hello.go", `// Package commands holds the app's commands. fletch gen lists every
// exported func returning cli.Command in commands_gen.go.
package commands

import (
	"context"
	"flag"
	"fmt"

	"github.com/fletchhq/fletch/cli"
)

// Hello is an example command: fletch hello --name Ada.
func Hello() cli.Command {
	return cli.Command{
		Name:    "hello",
		Summary: "Print a greeting",
		Usage:   "hello [--name <name>]",
		Flags:   func(fs *flag.FlagSet) { fs.String("name", "world", "who to greet") },
		Run: func(ctx context.Context, c *cli.Context) error {
			_, err := fmt.Fprintf(c.Stdout, "Hello, %s!\n", c.String("name"))
			return err
		},
	}
}
`},
	{"app/commands/commands_gen.go", scaffoldCommandsGen},
	{"app/pages/home.go", `package pages

// Home is the landing page. Its template is home.crest.
type Home struct {
	Name string
}
`},
	{"app/pages/home.crest", scaffoldHomeCrest},
	{"app/pages/home_crest.go", scaffoldHomeCrestGo},
	{"db/migrations/0001_init.sql", `CREATE TABLE notes (
  id INTEGER PRIMARY KEY,
  body TEXT NOT NULL,
  created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
`},
	{"assets/css/app.css", `:root {
  color-scheme: light dark;
  font-family: system-ui, sans-serif;
}

body {
  margin: 0;
}

.home {
  max-width: 40rem;
  margin: 4rem auto;
  padding: 0 1rem;
}
`},
}

const scaffoldCommandsGen = `// Code generated by fletch gen; DO NOT EDIT.

package commands

import (
	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/cli"
)

// All returns every command declared in this package.
func All() []cli.Command {
	return []cli.Command{
		Hello(),
	}
}

// Register adds every command in this package to a.
func Register(a *fletch.App) { a.Command(All()...) }
`

const scaffoldHomeCrest = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <title>{h.Name}</title>
</head>
<body>
  <main class="home">
    <h1>Welcome to {h.Name}</h1>
    <p>Edit app/pages/home.crest, then run fletch gen.</p>
  </main>
</body>
</html>
`

const scaffoldHomeCrestGo = `// Code generated by crest from home.crest. DO NOT EDIT.

// Template receiver: h, the lower-case initial of Home, which has no
// methods with a named receiver; a method would lend its receiver name.
// Put {receiver name} at the top of home.crest to choose the name.

package pages

import (
	"context"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/crest/slot"
	"io"
)

var crestTplHome0 = slot.Template{
	Fingerprint: "6e76304023f3e429",
	Statics: []string{
		"<!doctype html>\n<html lang=\"en\">\n<head>\n  <meta charset=\"utf-8\">\n  <title><!--f0-->",
		"<!--/f0--></title>\n</head>\n<body>\n  <main class=\"home\">\n    <h1>Welcome to <!--f1-->",
		"<!--/f1--></h1>\n    <p>Edit app/pages/home.crest, then run fletch gen.</p>\n  </main>\n</body>\n</html>\n",
	},
	Kinds: []slot.SlotKind{slot.Text, slot.Text},
	Names: []string{"", ""},
}

func (h Home) Render(ctx context.Context, crestW io.Writer) error {
	crestCW := crest.NewWriter(crestW)
	crestCW.Raw("<!doctype html>\n<html lang=\"en\">\n<head>\n  <meta charset=\"utf-8\">\n  <title>")
	crestCW.TextString(h.Name)
	crestCW.Raw("</title>\n</head>\n<body>\n  <main class=\"home\">\n    <h1>Welcome to ")
	crestCW.TextString(h.Name)
	crestCW.Raw("</h1>\n    <p>Edit app/pages/home.crest, then run fletch gen.</p>\n  </main>\n</body>\n</html>\n")
	return crestCW.Err()
}

func (h Home) RenderSlots(crestTrack *slot.Track) slot.Rendered {
	ctx := crestTrack.Context()
	_ = ctx
	crestD0 := map[int]any{}
	crestP0 := crestTrack.Prefix()
	_ = crestP0
	if crestTrack.Dirty("Name") {
		crestD0[0] = h.Name
	}
	if crestTrack.Dirty("Name") {
		crestD0[1] = h.Name
	}
	return slot.Rendered{Template: crestTplHome0, Dynamic: crestD0, Signals: nil, Handlers: nil}
}
`
