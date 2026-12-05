package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/data/migrate"
	"github.com/fletchhq/fletch/data/sqlite"
	fletchskills "github.com/fletchhq/fletch/skills"
)

// fletchApp writes a throwaway app module that requires this checkout of
// every Fletch module, plus files, and makes it the working directory.
func fletchApp(t *testing.T, files map[string]string) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	subs, err := discoverFletchSubmodules(root)
	if err != nil {
		t.Fatal(err)
	}
	gomod := "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch v0.0.0\n\nreplace github.com/fletchhq/fletch => " + root + "\n"
	for _, s := range subs {
		gomod += "replace " + s.Module + " => " + s.Dir + "\n"
	}
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	all := map[string]string{"go.mod": gomod, "go.sum": string(sum)}
	for k, v := range files {
		all[k] = v
	}
	for name, src := range all {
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

const appMain = `package main

import (
	"net/http"
	"os"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
)

func main() {
	app := fletch.New(fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/hello", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("hello"))
		}), router.WithName("hello"))
	}))
	if app.HandleInspectFlag(os.Args[1:], os.Stdout) {
		return
	}
	http.ListenAndServe(os.Getenv("FLETCH_ADDR"), app.Handler())
}
`

func runCLI(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return out.String(), errOut.String(), code
}

func TestAxInspectBuildsAndInspectsTheApp(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": appMain})
	out, errOut, code := runCLI(t, "inspect", "routes", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(errOut, "building") {
		t.Errorf("first inspect did not build the app: %q", errOut)
	}
	var routes []ax.RouteInfo
	if err := json.Unmarshal([]byte(out), &routes); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(routes, func(r ax.RouteInfo) bool { return r.Pattern == "/hello" && r.Name == "hello" }) {
		t.Fatalf("app route missing: %s", out)
	}

	out, errOut, code = runCLI(t, "ax", "inspect", "images", "--json")
	if code != 0 || strings.Contains(errOut, "building") {
		t.Fatalf("exit %d, rebuilt an unchanged app: %s", code, errOut)
	}
	var images ax.ImagesInspect
	if err := json.Unmarshal([]byte(out), &images); err != nil || images.MaxPixels == 0 {
		t.Fatalf("images section: %v\n%s", err, out)
	}

	out, _, code = runCLI(t, "inspect", "ax_inspect", "--json", "--args", `{"section":"elements"}`)
	var elements []ax.ElementInspect
	if code != 0 || json.Unmarshal([]byte(out), &elements) != nil || len(elements) != 1 || elements[0].Tag != "f:icon" {
		t.Fatalf("elements: exit %d\n%s", code, out)
	}

	out, _, code = runCLI(t, "inspect", "app_info", "--json")
	var info appInfoResult
	if code != 0 || json.Unmarshal([]byte(out), &info) != nil || !info.App || info.Module != "example.com/app" || info.Routes == 0 {
		t.Fatalf("app_info: exit %d\n%s", code, out)
	}

	if _, errOut, code := runCLI(t, "ax", "inspect", "bogus"); code != 2 || !strings.Contains(errOut, "unknown section") || strings.Contains(errOut, "usage:") {
		t.Fatalf("unknown section: exit %d stderr=%q", code, errOut)
	}
}

func TestInspectRefusesAppThatWouldStart(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": "package main\n\nfunc main() { select {} }\n"})
	out, _, code := runCLI(t, "inspect", "routes", "--json")
	if code != 1 || !strings.Contains(out, `"code":"app_not_inspectable"`) {
		t.Fatalf("exit %d: %s", code, out)
	}
}

// TestAxSyncDrift runs `fletch ax sync` on a real app and applies the #844
// drift rule to the files it wrote.
func TestAxSyncDrift(t *testing.T) {
	dir := fletchApp(t, map[string]string{
		"main.go":   appMain,
		"AGENTS.md": "# Team notes\n\nKeep PRs small.\n",
	})
	out, errOut, code := runCLI(t, "ax", "sync")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "wrote .agents/skills/crest-plugins/SKILL.md") || strings.Contains(out, "CLAUDE.md") {
		t.Errorf("wrote:\n%s", out)
	}
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".md") {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(dir, p)
			files[filepath.ToSlash(rel)] = string(b)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := files["CLAUDE.md"]; ok {
		t.Fatalf("fletch ax sync wrote CLAUDE.md")
	}
	agents := files["AGENTS.md"]
	if !strings.HasPrefix(agents, "# Team notes\n\nKeep PRs small.\n\n<!-- fletch:begin v"+fletch.Version+" -->\n") || !strings.Contains(agents, "- Elements: `<f:icon>`") {
		t.Fatalf("AGENTS.md:\n%s", agents)
	}
	app, err := loadApp(t.Context(), &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	skills, err := ax.LoadSkills(fletchskills.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != len(skills)+1 {
		t.Fatalf("generated %d Markdown files", len(files))
	}
	for _, err := range ax.CheckDrift(files, &app.report) {
		t.Error(err)
	}
	for _, name := range []string{".mcp.json", ax.DocsIndexFile} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
			t.Error(err)
		}
	}
	out, _, code = runCLI(t, "docs", "search", "keyed", "list", "--json")
	var hits []ax.DocHit
	if code != 0 || json.Unmarshal([]byte(out), &hits) != nil || len(hits) == 0 || hits[0].ID != "live-components#keyed-lists" {
		t.Fatalf("docs search from the synced index: %s", out)
	}
}

const routesSrc = `package main

import (
	"context"
	"net/http"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
)

type GetTask struct {
	ID int64 ` + "`path:\"id\"`" + `
}

type Open struct {
	fletch.Public
	Q string ` + "`query:\"q\"`" + `
}

type Lax struct {
	Q string ` + "`query:\"q\"`" + `
}

func (in *Lax) Authorize(ctx context.Context) error { return nil }

type DTO struct {
	Title string ` + "`json:\"title\"`" + `
}

func routes(r *router.Router) {
	ok := http.NotFoundHandler()
	r.Handle(http.MethodGet, "/a", ok, router.WithName("a"))
	r.Handle("GET", "/a", ok)
	r.Handle(http.MethodPost, "/b", ok, router.WithName("a"))
	api := r.Group("/api")
	api.Handle(http.MethodGet, "/u{id}", ok)
	api.Handle(http.MethodGet, "/a", ok)
}
`

func TestCheckJSON(t *testing.T) {
	fletchApp(t, map[string]string{
		"main.go":                       "package main\n\nfunc main() {}\n",
		"routes.go":                     routesSrc,
		"views/page.go":                 "package views\n\ntype Page struct{ Title string }\n\nfunc (p *Page) Noop() {}\n",
		"views/page.crest":              "<main>\n  <h1>{p.Title}</h1>\n  <p>{p.Missing}</p>\n  <link href={asset(\"app.css\")}>\n</main>\n",
		"views/other.go":                "package views\n\ntype Other struct{}\n",
		"views/other.crest":             "<div>\n  <script src={asset(\"js/app.js\")}></script>\n  <img src={asset(\"img/nope.png\")}>\n</div>\n",
		"assets/js/app.ts":              "export {}\n",
		"plugins/icon.go":               "package plugins\n\ntype Icon struct{}\n",
		"plugins/icon.crest":            "<span><f:icon name=\"lucide:check\" bogus=\"1\" /></span>\n",
		"assets/icons/lucide/check.svg": `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><path d="M2 2"/></svg>`,
	})
	out, errOut, code := runCLI(t, "check", "--json")
	if code != 1 {
		t.Fatalf("exit %d, want 1\n%s%s", code, out, errOut)
	}
	var diags []ax.Diagnostic
	if err := json.Unmarshal([]byte(out), &diags); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	type key struct {
		code, file string
		line       int
	}
	got := map[key]ax.Diagnostic{}
	for _, d := range diags {
		got[key{d.Code, d.File, d.Line}] = d
	}
	want := []key{
		{"W0102", "routes.go", 33},
		{"W0101", "routes.go", 34},
		{"W0103", "routes.go", 36},
		{"W0201", "routes.go", 11},
		{"W0207", "routes.go", 24},
		{"GO", "views/page.crest", 3},
		{"W0401", "views/page.crest", 4},
		{"W0401", "views/other.crest", 3},
		{"W0331", "plugins/icon.crest", 1},
	}
	for _, k := range want {
		d, ok := got[k]
		if !ok {
			t.Errorf("missing %+v in:\n%s", k, out)
			continue
		}
		if d.Message == "" || d.Col == 0 || d.Severity == "" {
			t.Errorf("incomplete diagnostic %+v", d)
		}
	}
	if len(diags) != len(want) {
		t.Errorf("got %d diagnostics, want %d:\n%s", len(diags), len(want), out)
	}
	if d := got[key{"GO", "views/page.crest", 3}]; !strings.Contains(d.Message, "Missing") || d.Col < 3 {
		t.Errorf("GO error not mapped to the template: %+v", d)
	}
	if d := got[key{"W0201", "routes.go", 11}]; !strings.Contains(d.Message, "GetTask") || d.Hint == "" {
		t.Errorf("W0201: %+v", d)
	}
	if d := got[key{"W0401", "views/other.crest", 3}]; !strings.Contains(d.Message, "img/nope.png") || d.Col != 13 {
		t.Errorf("W0401: %+v", d)
	}

	if _, _, code := runCLI(t, "check", "--json", "--cold-plugins", "--go=false"); code != 1 {
		t.Errorf("check --cold-plugins --go=false: exit %d", code)
	}
}

func TestCheckCleanApp(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": appMain})
	out, errOut, code := runCLI(t, "check", "--json")
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}

func TestGenWritesBindersAndRunsBob(t *testing.T) {
	dir := fletchApp(t, map[string]string{
		"api/tasks.go": "package api\n\nimport \"context\"\n\ntype ListTasks struct {\n\tBoardID int64 `path:\"id\"`\n}\n\nfunc (in *ListTasks) Authorize(ctx context.Context) error { return nil }\n",
		"bobgen.yaml":  "sqlite:\n  dsn: data/app.db\n",
	})
	var ran []string
	toolRunner.LookPath = func(tool string) (string, error) { return "/bin/" + tool, nil }
	toolRunner.Exec = func(_ context.Context, path string, c migrate.Command) error {
		ran = append(ran, path+" "+strings.Join(c.Args, " "))
		return nil
	}
	t.Cleanup(func() { toolRunner = migrate.Runner{} })

	if _, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, err := os.ReadFile(filepath.Join(dir, "api", "tasks_bind.go"))
	if err != nil || !bytes.Contains(b, []byte("func (in *ListTasks) Bind(")) {
		t.Fatalf("binder: %v\n%s", err, b)
	}
	if !slices.Equal(ran, []string{"/bin/bobgen-sqlite -c bobgen.yaml"}) {
		t.Fatalf("ran %q", ran)
	}
}

func TestDBMigrateAndDiff(t *testing.T) {
	dir := fletchApp(t, map[string]string{
		"db/migrations/001_init.sql":  "CREATE TABLE boards (id INTEGER PRIMARY KEY, name TEXT NOT NULL);\n",
		"db/migrations/002_tasks.sql": "CREATE TABLE tasks (id INTEGER PRIMARY KEY, board_id INTEGER REFERENCES boards(id));\n",
	})
	out, errOut, code := runCLI(t, "db", "migrate")
	if code != 0 || out != "applied 001_init\napplied 002_tasks\n" {
		t.Fatalf("exit %d: %q %s", code, out, errOut)
	}
	if out, _, _ := runCLI(t, "db", "migrate"); out != "up to date\n" {
		t.Fatalf("second run: %q", out)
	}
	db, err := sqlite.Open(filepath.Join(dir, "data", "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM tasks").Scan(&n); err != nil {
		t.Fatalf("tasks table: %v", err)
	}

	toolRunner.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	t.Cleanup(func() { toolRunner = migrate.Runner{} })
	if _, errOut, code := runCLI(t, "db", "diff", "add_tasks"); code != 1 || !strings.Contains(errOut, `"atlas" is not on PATH`) || !strings.Contains(errOut, "atlasgo") {
		t.Fatalf("missing atlas: exit %d: %s", code, errOut)
	}
	var ran []string
	toolRunner.LookPath = func(tool string) (string, error) { return tool, nil }
	toolRunner.Exec = func(_ context.Context, path string, c migrate.Command) error {
		ran = append(ran, path+" "+strings.Join(c.Args, " "))
		return nil
	}
	runCLI(t, "db", "diff", "add_tasks", "--env", "local")
	runCLI(t, "db", "migrate", "--atlas", "--env", "prod")
	if !slices.Equal(ran, []string{"atlas migrate diff add_tasks --env local", "atlas migrate apply --env prod"}) {
		t.Fatalf("ran %q", ran)
	}
	if _, _, code := runCLI(t, "db", "diff"); code != 2 {
		t.Fatalf("diff without a name: exit %d", code)
	}
}

func TestSchemaTool(t *testing.T) {
	fletchApp(t, map[string]string{"db/schema.sql": `-- boards
CREATE TABLE boards (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL DEFAULT 'untitled, really',
  created_at TIMESTAMP DEFAULT (datetime('now'))
);
/* tasks */
CREATE TABLE IF NOT EXISTS "tasks" (
  id INTEGER,
  board_id INTEGER NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
  title TEXT,
  PRIMARY KEY (id),
  FOREIGN KEY (title) REFERENCES titles (text)
);
CREATE UNIQUE INDEX tasks_board_title ON tasks (board_id, title);
`})
	out, errOut, code := runCLI(t, "inspect", "schema", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var res schemaResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Tables)
	want := `[{"name":"boards","columns":[{"name":"id","type":"INTEGER","primary_key":true},{"name":"name","type":"TEXT","not_null":true,"default":"'untitled, really'"},{"name":"created_at","type":"TIMESTAMP","default":"(datetime('now')"}]},` +
		`{"name":"tasks","columns":[{"name":"id","type":"INTEGER","primary_key":true},{"name":"board_id","type":"INTEGER","not_null":true},{"name":"title","type":"TEXT"}],"foreign_keys":[{"columns":["board_id"],"ref_table":"boards","ref_columns":["id"]},{"columns":["title"],"ref_table":"titles","ref_columns":["text"]}],"indexes":[{"name":"tasks_board_title","columns":["board_id","title"],"unique":true}]}]`
	if string(b) != want {
		t.Fatalf("tables:\n%s\nwant:\n%s", b, want)
	}
	out, _, code = runCLI(t, "inspect", "schema", "--json", "--args", `{"table":"nope"}`)
	if code != 1 || !strings.Contains(out, `"code":"no_table"`) {
		t.Fatalf("unknown table: exit %d %s", code, out)
	}
}

func TestMCPStdioServesTools(t *testing.T) {
	t.Chdir(t.TempDir())
	in := strings.NewReader(strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18"}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"routes","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"last_error","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"docs_search","arguments":{"query":"signals"}}}`,
	}, "\n"))
	var out, errOut bytes.Buffer
	if code := mcpCmd(t.Context(), nil, in, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("want 5 responses:\n%s", out.String())
	}
	if len(lines[1]) > 14<<10 {
		t.Errorf("tools/list is %d bytes", len(lines[1]))
	}
	for _, name := range []string{"ax_inspect", "docs_search", "live_state"} {
		if !strings.Contains(lines[1], `"name":"`+name+`"`) {
			t.Errorf("tools/list lacks %s", name)
		}
	}
	if !strings.Contains(lines[2], `\"pattern\":\"/assets/\"`) || strings.Contains(lines[2], "isError") {
		t.Errorf("routes: %s", lines[2])
	}
	if !strings.Contains(lines[3], `dev_not_running`) || !strings.Contains(lines[3], `"isError":true`) {
		t.Errorf("runtime tool without fletch dev: %s", lines[3])
	}
	if !strings.Contains(lines[4], `live-components#signals`) {
		t.Errorf("docs_search: %s", lines[4])
	}
}

func TestDocsCommands(t *testing.T) {
	out, _, code := runCLI(t, "docs", "path")
	root, _ := filepath.Abs("../../docs")
	if code != 0 || strings.TrimSpace(out) != root {
		t.Fatalf("docs path = %q (exit %d), want %s", out, code, root)
	}
	out, _, code = runCLI(t, "docs", "search", "--limit", "1", "cold", "plugins")
	if code != 0 || !strings.HasPrefix(out, "crest-plugins#determinism") {
		t.Fatalf("docs search: %q", out)
	}
	if _, _, code := runCLI(t, "docs", "search"); code != 2 {
		t.Fatalf("search without a query: exit %d", code)
	}
}

func TestCheckReportsNonPositionalGoErrors(t *testing.T) {
	fletchApp(t, map[string]string{
		"main.go":  "package main\n\nfunc main() {}\n",
		"other.go": "package other\n",
	})
	out, errOut, code := runCLI(t, "check", "--json")
	var diags []ax.Diagnostic
	if err := json.Unmarshal([]byte(out), &diags); err != nil {
		t.Fatalf("%v\n%s%s", err, out, errOut)
	}
	if code != 1 || len(diags) != 1 || diags[0].Code != "GO001" || diags[0].Severity != ax.SeverityError ||
		!strings.Contains(diags[0].Message, "found packages main") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}

// TestAppUnderCmd: an app whose main package is ./cmd/<name> is found by
// fletch ax inspect and built by fletch dev.
func TestAppUnderCmd(t *testing.T) {
	fletchApp(t, map[string]string{
		"cmd/app/main.go":   appMain,
		"cmd/tool/main.go":  "package main\n\nfunc main() {}\n",
		"fletch.plugins.go": pluginsGo,
	})
	out, errOut, code := runCLI(t, "inspect", "routes", "--json")
	if code != 0 || !strings.Contains(out, `"/hello"`) {
		t.Fatalf("inspect routes: exit %d\n%s%s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "ax", "inspect", "--json"); code != 0 || !strings.Contains(out, `"subsystems"`) {
		t.Fatalf("ax inspect: exit %d\n%s%s", code, out, errOut)
	}

	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.build = newDevBuilder(testLog{t}).build
	s.rebuild(t.Context())
	if code, body := get(t, ts.URL+"/hello", ""); code != 200 || body != "hello" {
		t.Fatalf("GET /hello through fletch dev: %d %q", code, body)
	}
}

func TestMainPackageDiscovery(t *testing.T) {
	fletchApp(t, map[string]string{
		"lib.go":             "package lib\n",
		"cmd/a/main.go":      "package main\n\nfunc main() {}\n",
		"cmd/b/main.go":      "package main\n\nfunc main() {}\n",
		"cmd/notmain/lib.go": "package notmain\n",
	})
	if _, _, err := mainPackage(); err == nil || !strings.Contains(err.Error(), "a, b") {
		t.Fatalf("two commands, neither named after the module: %v", err)
	}
	if err := os.MkdirAll("cmd/app", 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	if err := os.WriteFile("cmd/app/main.go", []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if pkg, files, err := mainPackage(); err != nil || pkg != "./cmd/app" || len(files) != 1 {
		t.Fatalf("several commands, one named after the module: %q %v %v", pkg, files, err)
	}
	if err := os.WriteFile("lib.go", []byte("package main\n\nfunc main() {}\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if pkg, _, err := mainPackage(); err != nil || pkg != "." {
		t.Fatalf("root main package: %q %v", pkg, err)
	}
}

// TestDetectAppAnyMainArgument: any argument expression to Main, RunCLI,
// or HandleInspectFlag counts, not only the spellings in the docs.
func TestDetectAppAnyMainArgument(t *testing.T) {
	for _, tc := range []struct {
		body string
		want appSource
	}{
		{"myCtx := context.Background()\n\tapp.New().Main(myCtx)", cliApp},
		{"app.New().Main(context.TODO())", cliApp},
		{"a := app.New()\n\ta.Main(newCtx())", cliApp},
		{"a := app.New()\n\tif err := a.RunCLI(context.Background(), argv()); err != nil {\n\t\tpanic(err)\n\t}", cliApp},
		{"a := app.New()\n\tw := os.Stdout\n\tif a.HandleInspectFlag(argv(), w) {\n\t\treturn\n\t}", inspectableApp},
		{"_ = app.New()", opaqueApp},
		{"// app.New().Main(ctx)\n\t_ = \"x.Main(ctx)\"", opaqueApp},
	} {
		main := "package main\n\nimport (\n\t\"context\"\n\t\"os\"\n\n\t\"example.com/app/app\"\n)\n\n" +
			"func newCtx() context.Context { return context.Background() }\n\nfunc argv() []string { return os.Args[1:] }\n\n" +
			"func main() {\n\t" + tc.body + "\n}\n"
		t.Run(tc.body, func(t *testing.T) {
			fletchApp(t, map[string]string{"main.go": main})
			if src, pkg, err := detectApp(); err != nil || src != tc.want || pkg != "." {
				t.Errorf("detectApp = %v %q %v, want %v", src, pkg, err, tc.want)
			}
		})
	}
}

// TestCLIAppWithACtxVariable: an app that ends main with
// app.New().Main(myCtx) gets the command proxy and AX discovery.
func TestCLIAppWithACtxVariable(t *testing.T) {
	fletchApp(t, map[string]string{
		"app/app.go": `package app

import (
	"net/http"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
)

func New() *fletch.App {
	return fletch.New(fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/hello", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}), router.WithName("hello"))
	}))
}
`,
		"main.go": `package main

import (
	"context"

	"example.com/app/app"
)

func main() {
	myCtx := context.Background()
	app.New().Main(myCtx)
}
`,
	})
	if out, errOut, code := runCLI(t, "routes", "--json"); code != 0 || !strings.Contains(out, `"/hello"`) {
		t.Fatalf("proxied routes: exit %d %q %q", code, out, errOut)
	}
	out, errOut, code := runCLI(t, "ax", "inspect", "commands", "--json")
	if code != 0 || !strings.Contains(out, `"serve"`) {
		t.Fatalf("ax inspect commands: exit %d %q %q", code, out, errOut)
	}
}

func TestGenWritesJSONEncoders(t *testing.T) {
	dir := fletchApp(t, map[string]string{
		"api/rows.go": "package api\n\n// Row is a response.\n//\n//fletch:json\ntype Row struct {\n\tID int `json:\"id\"`\n}\n",
	})
	if _, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	b, err := os.ReadFile(filepath.Join(dir, "api", "fletch_json.go"))
	if err != nil || !bytes.Contains(b, []byte("func (v Row) AppendJSON(dst []byte) []byte")) {
		t.Fatalf("encoder: %v\n%s", err, b)
	}
	if watchedFile("api/fletch_json.go") {
		t.Error("the dev watcher rebuilds on its own generated encoders")
	}
}
