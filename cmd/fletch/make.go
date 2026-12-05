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
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	nockgen "github.com/fletchhq/fletch/nock/gen"
)

// makeAliases are other names of make kinds: the Sight generators by the
// module's name.
var makeAliases = map[string]string{"sight": "resource", "admin": "resource", "sight-page": "admin-page"}

const makeUsage = `usage:
  fletch make module <name>                 modules/<name>/: module, routes, handlers, service, schema/, store, views, jobs, events, policy, test
  fletch make module domains                custom domains: table, store, verify jobs, TLS ask, admin resource
  fletch make handler <module> <name> [--method GET] [--path /<module>/<name>]
                                            an HTTP handler, registered in the module's routes
  fletch make live <module> <name>          a Live component with its template
  fletch make job <module> <name>           a Quiver job, registered in the module's jobs
  fletch make command <name>                commands/<name>.go
  fletch make policy <module> <name>        a policy type in modules/<module>/policy.go
  fletch make migration <name> [--sql]      a blank database/migrations/<timestamp>_<name>.sql
  fletch make seeder <name>                 database/seeders/<name>.go
  fletch make auth [--social] [--passkeys]  modules/auth/: register, login, remember-me, email verification, password reset,
                                            magic link, TOTP two-factor, sessions page, and the ui/emails they send
  fletch make email <name>                  ui/emails/<name>.{go,crest}, and ui/emails/layout.{go,crest} when missing
  fletch make resource <name> [--module m] [--table t] [--panel admin]
                                            a Sight admin resource over a Nock table, its sighttest test, and
                                            bootstrap/admin.go (also: fletch make sight|admin <name>)
  fletch make admin-page <name> [--module m] [--record <resource>]
                                            a Sight page (a Live view on sight/ui), or a record page of a resource
                                            (also: fletch make sight-page <name>)
  fletch make agent <name> [--module assistant]
                                            modules/<module>/agent_<name>.go: an agent constructor
  fletch make tool <name> [--module assistant]
                                            modules/<module>/tool_<name>.go: a typed tool with its input and output
  fletch make eval <name> [--module assistant]
                                            modules/<module>/evals/<name>_eval_test.go behind //go:build eval
  fletch make mcp-server <name> [--module assistant]
                                            modules/<module>/mcp_<name>.go: serve tools over MCP with a bearer token
  flags: --social    auth: add social sign-in (auth/oauth) and account linking
         --passkeys  auth: add passkey (WebAuthn) registration and sign-in
         --json  print what was written as JSON (failures too, as {"error":{"code","message","hint"}});
         --force  overwrite existing files`

var identRE = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// makeResult is what a generator wrote.
type makeResult struct {
	Kind string `json:"kind"`
	// Files are the files created; Updated are existing files an edit
	// registered the new part in.
	Files   []string `json:"files"`
	Updated []string `json:"updated,omitempty"`
	Hints   []string `json:"hints,omitempty"`
}

// makeError is a failure with a code and a hint, for --json.
type makeError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Hint    string `json:"hint,omitempty"`
}

func (e *makeError) Error() string { return e.Message }

func asMakeError(err error) *makeError {
	var me *makeError
	if errors.As(err, &me) {
		return me
	}
	return &makeError{Code: "make_failed", Message: err.Error()}
}

type maker struct {
	force  bool
	method string
	path   string
	// module, table, panel, and record are the flags of make resource and
	// make admin-page.
	modFlag, table, panel, record string
	// social and passkeys are the flags of make auth.
	social, passkeys bool
	res              makeResult
}

// edit runs fn, which may change file, and lists file as updated when it
// did.
func (m *maker) edit(file string, fn func() bool) bool {
	before, _ := os.ReadFile(file)
	ok := fn()
	if after, _ := os.ReadFile(file); string(before) != string(after) {
		m.updated(file)
	}
	return ok
}

func (m *maker) updated(file string) {
	f := filepath.ToSlash(file)
	if !slices.Contains(m.res.Updated, f) {
		m.res.Updated = append(m.res.Updated, f)
	}
}

func (m *maker) write(rel, content string) error {
	if _, err := os.Stat(rel); err == nil && !m.force {
		return &makeError{Code: "file_exists", Message: fmt.Sprintf("%s exists; pass --force to overwrite it", rel), Hint: "pass --force to overwrite it"}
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

// makeFail reports a failure: as {"error":{...}} on stdout with --json, and
// on stderr otherwise.
func makeFail(asJSON bool, stdout, stderr io.Writer, code int, e *makeError) int {
	if asJSON {
		writeValue(stdout, stderr, map[string]*makeError{"error": e})
		return code
	}
	fmt.Fprintf(stderr, "fletch make: %s\n", e.Message)
	if e.Hint != "" {
		fmt.Fprintf(stderr, "hint: %s\n", e.Hint)
	}
	return code
}

func makeCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("make", stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	force := fl.Bool("force", false, "overwrite existing files")
	method := fl.String("method", "GET", "handler: the HTTP method")
	path := fl.String("path", "", "handler: the route path (default /<module>/<name>)")
	fl.Bool("sql", false, "migration: write a manual SQL migration (the default)")
	module := fl.String("module", "", "resource, admin-page: the module; agent, tool, eval, mcp-server: the module (default assistant)")
	table := fl.String("table", "", "resource: the table (default <name>, or <name>s)")
	panel := fl.String("panel", "admin", "resource, admin-page: the panel bootstrap/admin.go creates")
	record := fl.String("record", "", "admin-page: make a record page of this resource")
	social := fl.Bool("social", false, "auth: add social sign-in and account linking")
	passkeys := fl.Bool("passkeys", false, "auth: add passkey registration and sign-in")
	wantJSON := slices.Contains(args, "--json") || slices.Contains(args, "-json")
	if err := fl.Parse(interspersed(args, "json", "force", "sql", "social", "passkeys")); err != nil || fl.NArg() < 1 {
		if wantJSON {
			return makeFail(true, stdout, stderr, 2, &makeError{Code: "usage", Message: "fletch make needs a kind and a name", Hint: "fletch make module|handler|live|job|command|policy|migration|seeder|email|resource|admin-page|agent|tool|eval|mcp-server <name...>"})
		}
		fmt.Fprintln(stderr, makeUsage)
		return 2
	}
	kind, rest := fl.Arg(0), fl.Args()[1:]
	if k, ok := makeAliases[kind]; ok {
		kind = k
	}
	want := map[string]int{"module": 1, "command": 1, "migration": 1, "seeder": 1, "email": 1, "resource": 1, "admin-page": 1, "agent": 1, "tool": 1, "eval": 1, "mcp-server": 1, "auth": 0, "handler": 2, "live": 2, "job": 2, "policy": 2}
	n, ok := want[kind]
	if !ok || len(rest) != n {
		if *asJSON {
			return makeFail(true, stdout, stderr, 2, &makeError{Code: "usage", Message: fmt.Sprintf("cannot make %q with %d name(s)", kind, len(rest)), Hint: "run fletch make for the list of generators"})
		}
		fmt.Fprintln(stderr, makeUsage)
		return 2
	}
	if kind == "email" {
		rest[0] = toSnake(rest[0])
	}
	for _, a := range rest {
		if !identRE.MatchString(a) {
			return makeFail(*asJSON, stdout, stderr, 2, &makeError{Code: "invalid_name", Message: fmt.Sprintf("fletch make %s: %q is not a name", kind, a), Hint: "use lower-case letters, digits, and '_', starting with a letter"})
		}
	}
	for _, v := range []string{*module, *table, *record} {
		if v != "" && !identRE.MatchString(v) {
			return makeFail(*asJSON, stdout, stderr, 2, &makeError{Code: "invalid_name", Message: fmt.Sprintf("fletch make %s: %q is not a name", kind, v), Hint: "use lower-case letters, digits, and '_', starting with a letter"})
		}
	}
	if !panelIDFlagRE.MatchString(*panel) {
		return makeFail(*asJSON, stdout, stderr, 2, &makeError{Code: "invalid_name", Message: fmt.Sprintf("--panel %q is not a panel id", *panel), Hint: "use lower-case letters, digits, and '-', starting with a letter"})
	}
	if kind == "handler" {
		*method = strings.ToUpper(*method)
		if !validMethods[*method] {
			return makeFail(*asJSON, stdout, stderr, 2, &makeError{Code: "invalid_method", Message: fmt.Sprintf("--method %q is not an HTTP method", *method), Hint: "use GET, POST, PUT, PATCH, DELETE, HEAD, or OPTIONS"})
		}
		if *path != "" && !strings.HasPrefix(*path, "/") {
			return makeFail(*asJSON, stdout, stderr, 2, &makeError{Code: "invalid_path", Message: fmt.Sprintf("--path %q must start with '/'", *path), Hint: "for example --path /posts/{id}"})
		}
	}
	if _, err := os.Stat("go.mod"); err != nil {
		return makeFail(*asJSON, stdout, stderr, 1, &makeError{Code: "no_app", Message: "run it in the app root, next to go.mod", Hint: "cd into the app, or create one with fletch new <name>"})
	}
	mk := &maker{force: *force, method: *method, path: *path, modFlag: *module, table: *table, panel: *panel, record: *record, social: *social, passkeys: *passkeys, res: makeResult{Kind: kind, Files: []string{}}}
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
	case "email":
		err = mk.email(ctx, rest[0], stderr)
	case "resource":
		err = mk.resource(rest[0])
	case "admin-page":
		err = mk.adminPage(ctx, rest[0], stderr)
	case "auth":
		err = mk.auth(ctx, stderr)
	case "agent":
		err = mk.agent(rest[0])
	case "tool":
		err = mk.tool(rest[0])
	case "eval":
		err = mk.eval(rest[0])
	case "mcp-server":
		err = mk.mcpServer(rest[0])
	}
	if err != nil {
		me := asMakeError(err)
		if !*asJSON {
			me = &makeError{Code: me.Code, Message: fmt.Sprintf("%s: %s", kind, me.Message), Hint: me.Hint}
			if me.Hint != "" && strings.Contains(me.Message, me.Hint) {
				me.Hint = ""
			}
		}
		return makeFail(*asJSON, stdout, stderr, 1, me)
	}
	if *asJSON {
		return writeValue(stdout, stderr, mk.res)
	}
	for _, f := range mk.res.Files {
		fmt.Fprintln(stdout, "created", f)
	}
	for _, f := range mk.res.Updated {
		fmt.Fprintln(stdout, "updated", f)
	}
	for _, h := range mk.res.Hints {
		fmt.Fprintln(stdout, "next:", h)
	}
	return 0
}

var panelIDFlagRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

var validMethods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true, "HEAD": true, "OPTIONS": true}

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

// toSnake turns PascalCase, camelCase, and kebab-case names into snake_case.
func toSnake(s string) string {
	var b strings.Builder
	rs := []rune(s)
	for i, r := range rs {
		switch {
		case r == '-' || r == ' ' || r == '_':
			if b.Len() > 0 && !strings.HasSuffix(b.String(), "_") {
				b.WriteByte('_')
			}
		case unicode.IsUpper(r):
			if i > 0 && rs[i-1] != '-' && rs[i-1] != '_' && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimRight(b.String(), "_")
}

// camel is pascal with a lower-case first letter, for unexported names.
func camel(s string) string {
	p := pascal(s)
	return strings.ToLower(p[:1]) + p[1:]
}

func moduleExists(mod string) error {
	if _, err := os.Stat(filepath.Join("modules", mod, "module.go")); err != nil {
		return &makeError{Code: "module_not_found", Message: fmt.Sprintf("no module %q", mod), Hint: "run fletch make module " + mod + " first"}
	}
	return nil
}

func (m *maker) fill(tmpl string, pairs ...string) string {
	mod, _ := modulePath()
	return strings.NewReplacer(append([]string{"{{module}}", mod}, pairs...)...).Replace(tmpl)
}

func (m *maker) module(ctx context.Context, name string, stderr io.Writer) error {
	if _, err := os.Stat(filepath.Join("modules", name)); err == nil && !m.force {
		return &makeError{Code: "file_exists", Message: fmt.Sprintf("modules/%s exists; pass --force to overwrite it", name), Hint: "pass --force to overwrite it"}
	}
	gen := nockgen.GoName(name)
	vars := []string{"{{pkg}}", name, "{{Pkg}}", pascal(name), "{{Gen}}", gen, "{{layouts}}", layoutsDir()}
	dir := filepath.Join("modules", name)
	templates := moduleTemplates
	if name == "domains" {
		templates = domainsModuleTemplates
		var rerr error
		m.edit("go.mod", func() bool {
			rerr = m.ensureRequires(domainsModule, adminModule, fletchModule+"/auth/rbac")
			return rerr == nil
		})
		if rerr != nil {
			return rerr
		}
	}
	for _, f := range templates {
		if err := m.write(filepath.Join(dir, filepath.FromSlash(f.path)), m.fill(f.content, vars...)); err != nil {
			return err
		}
	}
	if err := genNock(".", io.Discard); err != nil {
		return err
	}
	if name == "domains" {
		return m.domainsModule()
	}
	if err := genViews(ctx, "./modules/"+name+"/views", stderr); err != nil {
		return err
	}
	var added bool
	m.edit("bootstrap/app.go", func() bool {
		var merr error
		added, merr = mountInBootstrap(name)
		return merr == nil
	})
	if !added {
		mod, _ := modulePath()
		m.hint("mount it in bootstrap/app.go: import %s/modules/%s and add %s.New(db) to app.Mount(...)", mod, name, name)
	}
	m.hint("fletch gen, then fletch db generate %s, then fletch db migrate", "create_"+name)
	return nil
}

// layoutsDir is the app's page-layout package: ui/layouts, or layouts in an
// app scaffolded before shared UI moved under ui/.
func layoutsDir() string {
	if _, err := os.Stat(filepath.Join("ui", "layouts")); err != nil {
		if _, err := os.Stat("layouts"); err == nil {
			return "layouts"
		}
	}
	return "ui/layouts"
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
	method, path := m.method, m.path
	if method == "" {
		method = "GET"
	}
	if path == "" {
		path = "/" + mod + "/" + strings.ReplaceAll(name, "_", "-")
	}
	line := fmt.Sprintf(`a.Router().Handle(http.Method%s, %q, http.HandlerFunc(m.%s), router.WithName("%s.%s"))`, pascal(strings.ToLower(method)), path, camel(name), mod, name)
	routes := filepath.Join("modules", mod, "routes.go")
	if !m.edit(routes, func() bool {
		return insertInFunc(routes, "func (m *Module) routes(a *fletch.App) {", line)
	}) {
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
	routes := filepath.Join("modules", mod, "routes.go")
	if !m.edit(routes, func() bool {
		return insertInFunc(routes, "func (m *Module) routes(a *fletch.App) {", line)
	}) {
		m.hint("register it in modules/%s/routes.go: %s", mod, line)
		return nil
	}
	if !m.edit(routes, func() bool { return addImport(routes, "github.com/fletchhq/fletch/live") }) {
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
	if !m.edit(jobs, func() bool { return insertInFunc(jobs, "func (m *Module) jobs(a *fletch.App) {", line) }) {
		m.hint("register it in modules/%s/jobs.go: %s", mod, line)
		return nil
	}
	if !m.edit(jobs, func() bool { return addImport(jobs, "github.com/fletchhq/fletch/quiver") }) {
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
		return &makeError{Code: "already_declared", Message: fmt.Sprintf("%s already declares %sPolicy", filepath.ToSlash(file), pascal(name)), Hint: "pass --force to append it again"}
	}
	if err := os.WriteFile(file, append(b, []byte("\n"+body)...), 0o644); err != nil {
		return err
	}
	m.updated(file)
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

var goFileSuffixes = []string{
	"linux", "darwin", "windows", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "aix", "android", "ios", "js", "wasip1", "plan9", "illumos", "hurd",
	"386", "amd64", "arm", "arm64", "ppc64", "ppc64le", "mips", "mipsle", "mips64", "mips64le", "riscv64", "s390x", "wasm", "loong64",
}

func checkEmailName(name string) error {
	bad := func(msg, hint string) error {
		return &makeError{Code: "invalid_name", Message: msg, Hint: hint}
	}
	if name == "" || !identRE.MatchString(name) {
		return bad(fmt.Sprintf("%q is not an email name", name), "use lower-case letters, digits, and '_', starting with a letter")
	}
	if name == "layout" || pascal(name) == "Layout" {
		return bad(`"layout" is the shared email shell`, "pick another name for the email")
	}
	if strings.HasSuffix(name, "_test") {
		return bad(fmt.Sprintf("%q ends in _test, so Go treats %s.go as a test-only file", name, name), "pick a name that does not end in _test")
	}
	if strings.HasSuffix(name, "_crest") {
		return bad(fmt.Sprintf("%q ends in _crest, which collides with the generated %s.go", name, name), "pick a name that does not end in _crest")
	}
	for _, sfx := range goFileSuffixes {
		if strings.HasSuffix(name, "_"+sfx) {
			return bad(fmt.Sprintf("%q ends in _%s, a GOOS/GOARCH suffix: Go would exclude %s.go from most builds", name, sfx, name), "pick a name that does not end in a GOOS or GOARCH name")
		}
	}
	return nil
}

func (m *maker) email(ctx context.Context, name string, stderr io.Writer) error {
	if err := checkEmailName(name); err != nil {
		return err
	}
	dir := filepath.Join("ui", "emails")
	file := filepath.Join(dir, name)
	for _, ext := range []string{".go", ".crest"} {
		if _, err := os.Stat(file + ext); err == nil && !m.force {
			return &makeError{Code: "file_exists", Message: fmt.Sprintf("%s exists; pass --force to overwrite it", filepath.ToSlash(file+ext)), Hint: "pass --force to overwrite it"}
		}
	}
	layout := filepath.Join(dir, "layout")
	var fresh []string
	prev := map[string][]byte{}
	for _, p := range []string{layout + ".go", layout + ".crest", file + ".go", file + ".crest", layout + "_crest.go", file + "_crest.go"} {
		if b, err := os.ReadFile(p); err == nil {
			prev[filepath.ToSlash(p)] = b
		} else if strings.HasSuffix(p, "_crest.go") {
			fresh = append(fresh, p)
		}
	}
	cleanup := func() {
		for _, f := range m.res.Files {
			if b, ok := prev[f]; ok {
				_ = os.WriteFile(filepath.FromSlash(f), b, 0o644)
			} else {
				_ = os.Remove(filepath.FromSlash(f))
			}
		}
		for _, p := range []string{layout + "_crest.go", file + "_crest.go"} {
			if b, ok := prev[filepath.ToSlash(p)]; ok {
				_ = os.WriteFile(p, b, 0o644)
			}
		}
		for _, p := range fresh {
			_ = os.Remove(p)
		}
		m.res.Files = []string{}
	}
	for _, f := range []struct{ ext, content string }{{".go", emailLayoutGoTemplate}, {".crest", emailLayoutCrestTemplate}} {
		if _, err := os.Stat(layout + f.ext); err == nil {
			continue
		}
		if err := m.write(layout+f.ext, f.content); err != nil {
			cleanup()
			return err
		}
	}
	vars := []string{"{{name}}", name, "{{Name}}", pascal(name), "{{recv}}", strings.ToLower(pascal(name)[:1])}
	if err := m.write(file+".go", m.fill(emailGoTemplate, vars...)); err != nil {
		cleanup()
		return err
	}
	if err := m.write(file+".crest", m.fill(emailCrestTemplate, vars...)); err != nil {
		cleanup()
		return err
	}
	if err := genViews(ctx, "./ui/emails", stderr); err != nil {
		cleanup()
		return err
	}
	m.hint("fletch gen after editing the template; render it with mail.RenderHTML(ctx, emails.%s{...}) into mail.Message.HTML", pascal(name))
	return nil
}
