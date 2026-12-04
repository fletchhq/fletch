package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
)

func TestAxInspectJSON(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"ax", "inspect", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var rep struct {
		Fletch     string `json:"fletch"`
		Subsystems map[string]struct {
			Provider string `json:"provider"`
		} `json:"subsystems"`
		Assets *struct {
			Manifest *struct {
				Entries int `json:"entries"`
			} `json:"manifest"`
		} `json:"assets"`
		Images *struct {
			Formats   []string `json:"formats"`
			MaxPixels int      `json:"max_pixels"`
		} `json:"images"`
		Elements []struct {
			Tag    string `json:"tag"`
			Source string `json:"source"`
			Mode   string `json:"mode"`
			Attrs  []struct {
				Name string `json:"name"`
				Type string `json:"type"`
			} `json:"attrs"`
		} `json:"elements"`
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if rep.Fletch == "" || rep.Assets == nil || rep.Assets.Manifest == nil || rep.Images == nil || rep.Images.MaxPixels == 0 {
		t.Fatalf("missing sections:\n%s", out.String())
	}
	want := map[string]string{
		"assets": "assets.default", "images": "images.local", "storage": "storage.disk",
		"cache": "cache.memory", "quiver": "quiver.memory", "sessions": "auth.memorysessions",
		"auth": "auth.noauth", "pubsub": "pubsub.memory", "mailer": "mail.outbox",
	}
	if len(rep.Subsystems) != len(want) {
		t.Errorf("subsystems = %+v", rep.Subsystems)
	}
	for name, provider := range want {
		if rep.Subsystems[name].Provider != provider {
			t.Errorf("subsystem %s = %q, want %q", name, rep.Subsystems[name].Provider, provider)
		}
	}
	if len(rep.Elements) != 1 {
		t.Fatalf("elements = %+v", rep.Elements)
	}
	e := rep.Elements[0]
	if e.Tag != "f:icon" || e.Source != "github.com/fletchhq/fletch/elements/icon" || e.Mode != "static_or_runtime" ||
		len(e.Attrs) != 4 || e.Attrs[0].Name != "name" || e.Attrs[2].Type != "int" {
		t.Errorf("element = %+v", e)
	}
}

func TestInspectRoutesJSON(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"inspect", "routes", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var routes []struct {
		Method  string `json:"method"`
		Pattern string `json:"pattern"`
	}
	if err := json.Unmarshal(out.Bytes(), &routes); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	var assets, runtime bool
	for _, r := range routes {
		assets = assets || r.Method == "ANY" && r.Pattern == "/assets/"
		runtime = runtime || r.Method == "GET" && strings.HasPrefix(r.Pattern, "/_fletch/runtime.")
	}
	if !assets || !runtime {
		t.Fatalf("routes = %s", out.String())
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"ax"}, {"ax", "nope"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "usage:") {
			t.Errorf("%q: exit %d, stderr %q", args, code, errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"ax", "inspect", "extra"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "unknown section") {
		t.Errorf("ax inspect extra: exit %d, stderr %q", code, errOut.String())
	}
}

func TestInspectComponentsJSON(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"inspect", "components", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var comps []struct {
		Name    string `json:"name"`
		Package string `json:"package"`
	}
	if err := json.Unmarshal(out.Bytes(), &comps); err != nil || comps == nil {
		t.Fatalf("want a JSON array: %v\n%s", err, out.String())
	}
}

const pluginsGo = `//go:build fletchbuild

package main

import (
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/icon"
)

func main() { fletchbuild.Main(fletchbuild.Elements(icon.Element())) }
`

// genApp writes a throwaway app that depends on the local Fletch checkout
// and makes it the working directory.
func genApp(t *testing.T, plugins bool) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	gomod := "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n"
	for _, m := range []string{"", "assets", "assets/pipeline", "ax", "crest", "crest/tools", "images", "live", "router"} {
		path := strings.TrimSuffix("github.com/fletchhq/fletch/"+m, "/")
		gomod += "\nreplace " + path + " => " + filepath.Join(root, filepath.FromSlash(m)) + "\n"
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod":                        gomod,
		"go.sum":                        string(sum),
		"assets/icons/lucide/check.svg": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="M20 6 9 17l-5-5"/></svg>`,
		"views/page.go":                 "package views\n\nconst IconSize = 16\n\ntype Page struct{}\n",
		"views/page.crest":              "<p><f:icon name=\"lucide:check\" size={IconSize} /> done</p>\n",
	}
	if plugins {
		files["fletch.plugins.go"] = pluginsGo
	}
	for name, src := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Chdir(dir)
	return dir
}

func genOK(t *testing.T, dirs ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run(append([]string{"gen"}, dirs...), &out, &errOut); code != 0 {
		t.Fatalf("fletch gen: exit %d\n%s%s", code, out.String(), errOut.String())
	}
	return errOut.String()
}

const inlinedIcon = `width=\"16\" height=\"16\" aria-hidden=\"true\" focusable=\"false\"><path d=\"M20 6 9 17l-5-5\"/></svg> done`

func checkGenerated(t *testing.T, dir string) {
	t.Helper()
	code, err := os.ReadFile(filepath.Join(dir, "views", "page_crest.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(code), inlinedIcon) {
		t.Fatalf("icon not inlined:\n%s", code)
	}
}

func TestGenBuildsAndCachesPluginCompiler(t *testing.T) {
	dir := genApp(t, true)
	bin := filepath.Join(dir, ".fletch", "bin", "compiler")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}

	if log := genOK(t, "./views"); !strings.Contains(log, "building") {
		t.Fatalf("first run did not build the compiler: %q", log)
	}
	checkGenerated(t, dir)
	first, err := os.Stat(bin)
	if err != nil {
		t.Fatal(err)
	}

	os.Remove(filepath.Join(dir, "views", "page_crest.go"))
	if log := genOK(t, "./views"); strings.Contains(log, "building") {
		t.Fatalf("second run rebuilt an up-to-date compiler: %q", log)
	}
	checkGenerated(t, dir)
	second, err := os.Stat(bin)
	if err != nil || !second.ModTime().Equal(first.ModTime()) {
		t.Fatalf("compiler binary changed on a cached run: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "fletch.plugins.go"), []byte(pluginsGo+"\n// changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if log := genOK(t, "./views"); !strings.Contains(log, "building") {
		t.Fatalf("a changed fletch.plugins.go did not rebuild: %q", log)
	}
}

func TestGenRebuildsWhenImportedLocalPackageChanges(t *testing.T) {
	dir := genApp(t, false)
	files := map[string]string{
		"fletch.plugins.go": `//go:build fletchbuild

package main

import (
	"example.com/app/config"
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/icon"
)

func main() { fletchbuild.Main(fletchbuild.Elements(icon.Element(icon.WithDir(config.IconDir)))) }
`,
		"config/config.go":                "package config\n\nimport \"example.com/app/config/paths\"\n\nvar IconDir = paths.Assets + \"/icons\"\n",
		"config/paths/paths.go":           "package paths\n\nconst Assets = \"assets\"\n",
		"config/draft.go":                 "//go:build ignore\n\npackage config\nimport (\n",
		"assets/icons2/lucide/check.svg":  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="M2 2h20"/></svg>`,
		"assets2/icons2/lucide/check.svg": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="M3 3h18"/></svg>`,
	}
	for name, src := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	page := filepath.Join(dir, "views", "page_crest.go")
	expect := func(path string) {
		t.Helper()
		code, err := os.ReadFile(page)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(code), `<path d=\"`+path+`\"/>`) {
			t.Fatalf("want icon path %q in:\n%s", path, code)
		}
	}

	if log := genOK(t, "./views"); !strings.Contains(log, "building") {
		t.Fatalf("first run did not build the compiler: %q", log)
	}
	expect("M20 6 9 17l-5-5")

	steps := []struct{ file, src, path string }{
		{"config/config.go", "package config\n\nimport \"example.com/app/config/paths\"\n\nvar IconDir = paths.Assets + \"/icons2\"\n", "M2 2h20"},
		{"config/paths/paths.go", "package paths\n\nconst Assets = \"assets2\"\n", "M3 3h18"},
	}
	for _, s := range steps {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(s.file)), []byte(s.src), 0o644); err != nil {
			t.Fatal(err)
		}
		if log := genOK(t, "./views"); !strings.Contains(log, "building") {
			t.Fatalf("changing %s did not rebuild the compiler: %q", s.file, log)
		}
		expect(s.path)
	}

	if err := os.WriteFile(filepath.Join(dir, "config", "draft.go"), []byte("//go:build ignore\n\npackage config\nimport (\n// edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if log := genOK(t, "./views"); strings.Contains(log, "building") {
		t.Fatalf("changing build-excluded file rebuilt the compiler: %q", log)
	}
}

func TestGenWithoutPluginsUsesBuiltins(t *testing.T) {
	dir := genApp(t, false)
	genOK(t, "./views")
	checkGenerated(t, dir)
	if _, err := os.Stat(filepath.Join(dir, ".fletch")); err == nil {
		t.Fatal("no fletch.plugins.go, but .fletch was created")
	}
}

func TestHelpAndVersion(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"help"}, {"gen", "--help"}, {"gen", "-h"}, {"make", "--help"}, {"db", "--help"}} {
		var out, errOut bytes.Buffer
		if code := run(args, &out, &errOut); code != 0 || errOut.Len() != 0 || !strings.Contains(out.String(), "usage:") {
			t.Errorf("%q: exit %d, stdout %q, stderr %q", args, code, out.String(), errOut.String())
		}
	}
	var out, errOut bytes.Buffer
	run([]string{"gen", "--help"}, &out, &errOut)
	if !strings.Contains(out.String(), "fletch gen") || strings.Contains(out.String(), "Usage of") || strings.Contains(out.String(), "fletch db") {
		t.Errorf("gen --help = %q", out.String())
	}
	for _, flag := range []string{"version", "--version", "-v"} {
		out.Reset()
		if code := run([]string{flag}, &out, &errOut); code != 0 || out.String() != "fletch "+fletch.Version+"\n" {
			t.Errorf("%s: exit %d %q", flag, code, out.String())
		}
	}
}

func TestUsageListsEveryCommand(t *testing.T) {
	for _, c := range []string{"new", "dev", "build", "gen", "check", "make", "db", "config", "credentials", "storage", "jobs", "assets", "ax", "docs", "mod", "upgrade", "tls", "dns", "link", "unlink", "sites", "proxy", "mcp", "lsp", "state", "version"} {
		if !strings.Contains(usage, "fletch "+c) {
			t.Errorf("usage does not list %q", c)
		}
	}
	for _, stale := range []string{"Bob", "Atlas", "app/commands"} {
		if strings.Contains(usage, stale) {
			t.Errorf("usage still mentions %q", stale)
		}
	}
}

func TestUnknownCommandIsCrisp(t *testing.T) {
	t.Chdir(t.TempDir())
	var out, errOut bytes.Buffer
	if code := run([]string{"biuld"}, &out, &errOut); code != 2 {
		t.Fatalf("exit %d", code)
	}
	if got := errOut.String(); got != "fletch: unknown command \"biuld\"\nrun 'fletch --help' to see available commands\n" {
		t.Errorf("stderr = %q", got)
	}
}

func TestDocsListAndShow(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{{"docs"}, {"docs", "list"}} {
		out, errOut, code := runCLI(t, args...)
		if code != 0 || !strings.Contains(out, "quiver") || !strings.Contains(out, "modules") {
			t.Fatalf("%v: exit %d %q %q", args, code, out, errOut)
		}
	}
	out, _, code := runCLI(t, "docs", "list", "--json")
	var topics []docTopic
	if code != 0 || json.Unmarshal([]byte(out), &topics) != nil || len(topics) < 5 {
		t.Fatalf("docs list --json: exit %d %q", code, out)
	}
	if out, _, code = runCLI(t, "docs", "show", "quiver"); code != 0 || !strings.HasPrefix(out, "# Quiver") {
		t.Errorf("docs show quiver: exit %d %q", code, out)
	}
	if _, errOut, code := runCLI(t, "docs", "show", "nope"); code != 1 || !strings.Contains(errOut, "unknown topic") {
		t.Errorf("docs show nope: exit %d %q", code, errOut)
	}
}
