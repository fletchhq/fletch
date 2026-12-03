package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	nockgen "github.com/fletchhq/fletch/nock/gen"
)

const makeUsage = `usage:
  fletch make module <name>                 modules/<name>/: module, routes, handlers, service, schema, store, views, jobs, events, policy, test
  fletch make handler <module> <name>       an HTTP handler, registered in the module's routes
  fletch make live <module> <name>          a Live component with its template
  fletch make job <module> <name>           a Quiver job, registered in the module's jobs
  fletch make command <name>                commands/<name>.go
  fletch make policy <module> <name>        a policy type in modules/<module>/policy.go
  fletch make migration <name> [--sql]      a blank database/migrations/<timestamp>_<name>.sql
  fletch make seeder <name>                 database/seeders/<name>.go
  flags: --json  print what was written as JSON;  --force  overwrite existing files`

var identRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// makeResult is what a generator wrote.
type makeResult struct {
	Kind  string   `json:"kind"`
	Files []string `json:"files"`
	Hints []string `json:"hints,omitempty"`
}

type maker struct {
	force bool
	res   makeResult
}

func (m *maker) write(rel, content string) error {
	if _, err := os.Stat(rel); err == nil && !m.force {
		return fmt.Errorf("%s exists; pass --force to overwrite it", rel)
	}
	if err := os.MkdirAll(filepath.Dir(rel), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(rel, []byte(content), 0o644); err != nil {
		return err
	}
	m.res.Files = append(m.res.Files, filepath.ToSlash(rel))
	return nil
}

func (m *maker) hint(format string, args ...any) {
	m.res.Hints = append(m.res.Hints, fmt.Sprintf(format, args...))
}

func makeCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("make", stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	force := fl.Bool("force", false, "overwrite existing files")
	fl.Bool("sql", false, "migration: write a manual SQL migration (the default)")
	if err := fl.Parse(interspersed(args, "json", "force", "sql")); err != nil || fl.NArg() < 2 {
		fmt.Fprintln(stderr, makeUsage)
		return 2
	}
	kind, rest := fl.Arg(0), fl.Args()[1:]
	want := map[string]int{"module": 1, "command": 1, "migration": 1, "seeder": 1, "handler": 2, "live": 2, "job": 2, "policy": 2}
	n, ok := want[kind]
	if !ok || len(rest) != n {
		fmt.Fprintln(stderr, makeUsage)
		return 2
	}
	for _, a := range rest {
		if !identRE.MatchString(a) {
			fmt.Fprintf(stderr, "fletch make %s: %q is not a name: use lower-case letters, digits, and '_', starting with a letter\n", kind, a)
			return 2
		}
	}
	if _, err := os.Stat("go.mod"); err != nil {
		fmt.Fprintln(stderr, "fletch make: run it in the app root, next to go.mod")
		return 1
	}
	mk := &maker{force: *force, res: makeResult{Kind: kind, Files: []string{}}}
	var err error
	switch kind {
	case "module":
		err = mk.module(ctx, rest[0], stderr)
	case "handler":
		err = mk.handler(rest[0], rest[1])
	case "live":
		err = mk.live(ctx, rest[0], rest[1], stderr)
	case "job":
		err = mk.job(rest[0], rest[1])
	case "command":
		err = mk.command(rest[0])
	case "policy":
		err = mk.policy(rest[0], rest[1])
	case "migration":
		err = mk.migration(rest[0])
	case "seeder":
		err = mk.seeder(rest[0])
	}
	if err != nil {
		fmt.Fprintf(stderr, "fletch make %s: %v\n", kind, err)
		return 1
	}
	if *asJSON {
		return writeValue(stdout, stderr, mk.res)
	}
	for _, f := range mk.res.Files {
		fmt.Fprintln(stdout, "created", f)
	}
	for _, h := range mk.res.Hints {
		fmt.Fprintln(stdout, "next:", h)
	}
	return 0
}

func pascal(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if r == '_' {
			up = true
			continue
		}
		if up {
			r = unicode.ToUpper(r)
			up = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// camel is pascal with a lower-case first letter, for unexported names.
func camel(s string) string {
	p := pascal(s)
	return strings.ToLower(p[:1]) + p[1:]
}

func moduleExists(mod string) error {
	if _, err := os.Stat(filepath.Join("modules", mod, "module.go")); err != nil {
		return fmt.Errorf("no module %q: run fletch make module %s first", mod, mod)
	}
	return nil
}

func (m *maker) fill(tmpl string, pairs ...string) string {
	mod, _ := modulePath()
	return strings.NewReplacer(append([]string{"{{module}}", mod}, pairs...)...).Replace(tmpl)
}

func (m *maker) module(ctx context.Context, name string, stderr io.Writer) error {
	if _, err := os.Stat(filepath.Join("modules", name)); err == nil && !m.force {
		return fmt.Errorf("modules/%s exists; pass --force to overwrite it", name)
	}
	gen := nockgen.GoName(name)
	vars := []string{"{{pkg}}", name, "{{Pkg}}", pascal(name), "{{Gen}}", gen}
	dir := filepath.Join("modules", name)
	for _, f := range moduleTemplates {
		if err := m.write(filepath.Join(dir, filepath.FromSlash(f.path)), m.fill(f.content, vars...)); err != nil {
			return err
		}
	}
	if err := genNock(".", io.Discard); err != nil {
		return err
	}
	if err := genViews(ctx, "./modules/"+name+"/views", stderr); err != nil {
		return err
	}
	if added, err := mountInBootstrap(name); err != nil || !added {
		mod, _ := modulePath()
		m.hint("mount it in bootstrap/app.go: import %s/modules/%s and add %s.New(db) to app.Mount(...)", mod, name, name)
	}
	m.hint("fletch db generate %s, then fletch db migrate", "create_"+name)
	return nil
}

// genViews compiles the Crest templates in dir.
func genViews(ctx context.Context, dir string, stderr io.Writer) error {
	if code := genTemplates(ctx, []string{dir}, io.Discard, stderr); code != 0 {
		return errors.New("compiling the templates failed")
	}
	return nil
}

var bootstrapMountRE = regexp.MustCompile(`(app\.Mount\((?:\n[^\n]*)*?)(\n\t\); err != nil)`)

// mountInBootstrap adds the module to the app.Mount call of bootstrap/app.go
// and reports whether it could.
func mountInBootstrap(name string) (bool, error) {
	const file = "bootstrap/app.go"
	b, err := os.ReadFile(file)
	if err != nil {
		return false, err
	}
	src := string(b)
	mod, err := modulePath()
	if err != nil {
		return false, err
	}
	imp := "\"" + mod + "/modules/" + name + "\""
	if strings.Contains(src, imp) {
		return true, nil
	}
	if !bootstrapMountRE.MatchString(src) || !strings.Contains(src, "\t\""+mod+"/config\"\n") {
		return false, nil
	}
	src = bootstrapMountRE.ReplaceAllString(src, "${1}\n\t\t"+name+".New(db),${2}")
	src = strings.Replace(src, "\t\""+mod+"/config\"\n", "\t\""+mod+"/config\"\n\t"+imp+"\n", 1)
	src = sortImportBlock(src)
	return true, os.WriteFile(file, []byte(src), 0o644)
}

// sortImportBlock sorts the last import group of src, where the app's own
// packages are.
func sortImportBlock(src string) string {
	start := strings.Index(src, "import (\n")
	if start < 0 {
		return src
	}
	end := strings.Index(src[start:], "\n)\n")
	if end < 0 {
		return src
	}
	block := src[start+len("import (\n") : start+end]
	groups := strings.Split(block, "\n\n")
	last := strings.Split(groups[len(groups)-1], "\n")
	sortStrings(last)
	groups[len(groups)-1] = strings.Join(last, "\n")
	return src[:start] + "import (\n" + strings.Join(groups, "\n\n") + src[start+end:]
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// insertInFunc adds line at the end of the body of the function that starts
// with sig in file, and reports whether it could.
func insertInFunc(file, sig, line string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	src := string(b)
	i := strings.Index(src, sig)
	if i < 0 {
		return false
	}
	j := strings.Index(src[i:], "\n}\n")
	if j < 0 {
		return false
	}
	at := i + j
	if strings.Contains(src[i:at], strings.TrimSpace(line)) {
		return true
	}
	src = src[:at] + "\n\t" + line + src[at:]
	return os.WriteFile(file, []byte(src), 0o644) == nil
}

func (m *maker) handler(mod, name string) error {
	if err := moduleExists(mod); err != nil {
		return err
	}
	vars := []string{"{{pkg}}", mod, "{{name}}", name, "{{Name}}", pascal(name), "{{camel}}", camel(name)}
	file := filepath.Join("modules", mod, "handler_"+name+".go")
	if err := m.write(file, m.fill(handlerTemplate, vars...)); err != nil {
		return err
	}
	line := fmt.Sprintf(`a.Router().Handle(http.MethodGet, "/%s/%s", http.HandlerFunc(m.%s), router.WithName("%s.%s"))`, mod, strings.ReplaceAll(name, "_", "-"), camel(name), mod, name)
	if !insertInFunc(filepath.Join("modules", mod, "routes.go"), "func (m *Module) routes(a *fletch.App) {", line) {
		m.hint("register it in modules/%s/routes.go: %s", mod, line)
	}
	return nil
}

func (m *maker) live(ctx context.Context, mod, name string, stderr io.Writer) error {
	if err := moduleExists(mod); err != nil {
		return err
	}
	vars := []string{"{{pkg}}", mod, "{{name}}", name, "{{Name}}", pascal(name), "{{recv}}", strings.ToLower(pascal(name)[:1])}
	base := filepath.Join("modules", mod, name)
	if err := m.write(base+".go", m.fill(liveGoTemplate, vars...)); err != nil {
		return err
	}
	if err := m.write(base+".crest", m.fill(liveCrestTemplate, vars...)); err != nil {
		return err
	}
	if err := genViews(ctx, "./modules/"+mod, stderr); err != nil {
		return err
	}
	line := fmt.Sprintf(`fletch.MountLive(a.Router(), "%s.%s", "/%s/%s", func() live.Component { return &%s{} })`, mod, name, mod, strings.ReplaceAll(name, "_", "-"), pascal(name))
	if !insertInFunc(filepath.Join("modules", mod, "routes.go"), "func (m *Module) routes(a *fletch.App) {", line) {
		m.hint("register it in modules/%s/routes.go: %s", mod, line)
		return nil
	}
	if !addImport(filepath.Join("modules", mod, "routes.go"), "github.com/fletchhq/fletch/live") {
		m.hint("import github.com/fletchhq/fletch/live in modules/%s/routes.go", mod)
	}
	return nil
}

// addImport adds path to the first import block of file when it is missing.
func addImport(file, path string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	src := string(b)
	if strings.Contains(src, "\""+path+"\"") {
		return true
	}
	i := strings.Index(src, "import (\n")
	if i < 0 {
		return false
	}
	j := strings.Index(src[i:], "\n)\n")
	if j < 0 {
		return false
	}
	block := src[i+len("import (\n") : i+j]
	groups := strings.Split(block, "\n\n")
	gi := 0
	for k, g := range groups {
		if strings.Contains(g, "github.com/") {
			gi = k
		}
	}
	lines := strings.Split(groups[gi], "\n")
	lines = append(lines, "\t\""+path+"\"")
	sortStrings(lines)
	groups[gi] = strings.Join(lines, "\n")
	return os.WriteFile(file, []byte(src[:i]+"import (\n"+strings.Join(groups, "\n\n")+src[i+j:]), 0o644) == nil
}

func (m *maker) job(mod, name string) error {
	if err := moduleExists(mod); err != nil {
		return err
	}
	vars := []string{"{{pkg}}", mod, "{{name}}", name, "{{Name}}", pascal(name), "{{camel}}", camel(name)}
	if err := m.write(filepath.Join("modules", mod, "job_"+name+".go"), m.fill(jobTemplate, vars...)); err != nil {
		return err
	}
	jobs := filepath.Join("modules", mod, "jobs.go")
	line := fmt.Sprintf("quiver.Handle(a.Quiver(), m.run%s)", pascal(name))
	if !insertInFunc(jobs, "func (m *Module) jobs(a *fletch.App) {", line) {
		m.hint("register it in modules/%s/jobs.go: %s", mod, line)
		return nil
	}
	if !addImport(jobs, "github.com/fletchhq/fletch/quiver") {
		m.hint("import github.com/fletchhq/fletch/quiver in modules/%s/jobs.go", mod)
	}
	return nil
}

func (m *maker) command(name string) error {
	vars := []string{"{{name}}", strings.ReplaceAll(name, "_", "-"), "{{Name}}", pascal(name)}
	if err := m.write(filepath.Join("commands", name+".go"), m.fill(commandTemplate, vars...)); err != nil {
		return err
	}
	if err := genCommands("."); err != nil {
		return err
	}
	m.res.Files = append(m.res.Files, "commands/"+commandsGenFile)
	return nil
}

func (m *maker) policy(mod, name string) error {
	if err := moduleExists(mod); err != nil {
		return err
	}
	file := filepath.Join("modules", mod, "policy.go")
	body := m.fill(policyType, "{{name}}", name, "{{Name}}", pascal(name))
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return m.write(file, "package "+mod+"\n\n"+body)
	}
	if err != nil {
		return err
	}
	if strings.Contains(string(b), "type "+pascal(name)+"Policy ") && !m.force {
		return fmt.Errorf("%s already declares %sPolicy", filepath.ToSlash(file), pascal(name))
	}
	if err := os.WriteFile(file, append(b, []byte("\n"+body)...), 0o644); err != nil {
		return err
	}
	m.res.Files = append(m.res.Files, filepath.ToSlash(file))
	return nil
}

var versionHeadRE = regexp.MustCompile(`^(\d+)_`)

func (m *maker) migration(name string) error {
	dir := migrationsDir
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		if _, lerr := os.Stat(legacyMigDir); lerr == nil {
			dir = legacyMigDir
		}
	}
	version, _ := strconv.ParseUint(time.Now().UTC().Format("20060102150405"), 10, 64)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if mt := versionHeadRE.FindStringSubmatch(e.Name()); mt != nil {
			if v, err := strconv.ParseUint(mt[1], 10, 64); err == nil && v >= version {
				version = v + 1
			}
		}
	}
	file := filepath.Join(dir, fmt.Sprintf("%d_%s.sql", version, name))
	if err := m.write(file, "-- +fletch up\n\n-- +fletch down\n"); err != nil {
		return err
	}
	m.hint("write the SQL, then fletch db migrate; fletch db generate never touches this file")
	return nil
}

func (m *maker) seeder(name string) error {
	if st, err := os.Stat(filepath.Join("database", "seeders")); err != nil || !st.IsDir() {
		return errors.New("no database/seeders package: it comes with fletch new")
	}
	vars := []string{"{{name}}", name, "{{Name}}", pascal(name)}
	if err := m.write(filepath.Join("database", "seeders", name+".go"), m.fill(seederTemplate, vars...)); err != nil {
		return err
	}
	m.hint("fletch db seed runs it with the other seeders, in file order")
	return nil
}
