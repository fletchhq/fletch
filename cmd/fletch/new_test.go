package main

import (
	"encoding/json"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
)

func goIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=-mod=readonly")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

// scaffoldRoot is the Fletch checkout the scaffolded app builds against.
// The scaffold mounts modules with fletch.Module and App.Mount; until the
// checkout declares them, scaffoldRoot returns a copy that does.
// tidyScaffold runs go mod tidy in dir, the step fletch new and fletch make
// print when a scaffold requires a module from outside the Fletch
// checkout, such as aikit or sight: go.sum then gets its lines from the
// module proxy.
func tidyScaffold(t *testing.T, dir string) {
	t.Helper()
	cmd := exec.Command("go", "mod", "tidy")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go mod tidy: %v\n%s", err, out)
	}
}

// syncAIKitSkills runs fletch ax sync in an agent app after go mod tidy, as
// fletch new tells the user to, and checks it wrote aikit's skills.
func syncAIKitSkills(t *testing.T, dir string) {
	t.Helper()
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	out, errOut, code := runCLI(t, "ax", "sync")
	if code != 0 || !strings.Contains(out, "wrote .agents/skills/agents/SKILL.md") {
		t.Fatalf("ax sync in the agent app: exit %d %s %s", code, out, errOut)
	}
}

func scaffoldRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	goFiles, _ := filepath.Glob(filepath.Join(root, "*.go"))
	for _, f := range goFiles {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "type Module interface") {
			return root
		}
	}
	dst := filepath.Join(t.TempDir(), "fletch")
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == ".fletch" || d.Name() == "node_modules" || rel == "cmd/fletch" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	shim := "package fletch\n\ntype Module interface {\n\tName() string\n\tRegister(a *App) error\n}\n\nfunc (a *App) Mount(mods ...Module) error {\n\tfor _, m := range mods {\n\t\tif err := m.Register(a); err != nil {\n\t\t\treturn err\n\t\t}\n\t}\n\treturn nil\n}\n"
	if err := os.WriteFile(filepath.Join(dst, "module_shim.go"), []byte(shim), 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

func TestNewScaffoldsABuildableTestableApp(t *testing.T) {
	root := scaffoldRoot(t)
	dir := filepath.Join(t.TempDir(), "demo")
	out, errOut, code := runCLI(t, "new", "demo", "--dir", dir, "--module", "example.com/demo", "--fletch-path", root)
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	for _, f := range []string{
		"go.mod", "go.sum", "fletch.plugins.go", ".gitignore", "main.go", ".fletch/scaffold.json",
		"bootstrap/app.go", "bootstrap/assets.go", "config/config.go", "config/app.yaml", "config/database.yaml", "config/mail.yaml", "config/environments/production.yaml", "commands/hello.go", "commands/commands_gen.go",
		"modules/home/module.go", "modules/home/routes.go", "modules/home/handlers.go", "modules/home/service.go",
		"modules/home/schema.go", "modules/home/schema_gen.go", "modules/home/module_test.go",
		"modules/home/views/index.crest", "modules/home/views/index.go", "modules/home/views/index_crest.go",
		"ui/layouts/app.crest", "ui/layouts/app.go", "ui/components/badge.crest", "ui/components/badge.go", "ui/partials/nav.crest", "ui/partials/nav.go", "resources/css/app.css", "resources/js/app.js",
		"database/seeders/seeders.go", "database/migrations/snapshot.json", "database/migrations/20260101000000_create_notes.sql",
		"public/.gitkeep", "storage/.gitkeep", "tests/app_test.go",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	for _, banned := range []string{"internal", "cmd", "tools", "app", "db", "assets", "layouts", "components", "partials", "ui/badge.crest", "ui/badge.go"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(banned))); err == nil {
			t.Errorf("the scaffold must not have %s", banned)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "fletch.plugins.go")); !strings.HasPrefix(string(b), "//go:build fletchbuild") {
		t.Errorf("fletch.plugins.go is not build-tagged:\n%s", b)
	}
	mod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	for _, want := range []string{"module example.com/demo", "github.com/fletchhq/fletch => " + filepath.ToSlash(root), "github.com/fletchhq/fletch/quiver/sqlite => " + filepath.ToSlash(root) + "/quiver/sqlite", "github.com/fletchhq/fletch/nock/sqlite => " + filepath.ToSlash(root) + "/nock/sqlite", "github.com/fletchhq/fletch/data/postgres => " + filepath.ToSlash(root) + "/data/postgres", "github.com/fletchhq/fletch/config v" + fletch.Version, "github.com/fletchhq/fletch/config => " + filepath.ToSlash(root) + "/config"} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, mod)
		}
	}

	goIn(t, dir, "build", "./...")
	goIn(t, dir, "vet", "./...")
	out = goIn(t, dir, "test", "-count=1", "./...")
	for _, want := range []string{"ok  \texample.com/demo/modules/home", "ok  \texample.com/demo/tests"} {
		if !strings.Contains(out, want) {
			t.Fatalf("scaffold tests did not run (%q):\n%s", want, out)
		}
	}

	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=readonly")
	genned := map[string]string{}
	for _, f := range []string{"modules/home/views/index_crest.go", "ui/layouts/app_crest.go", "ui/components/badge_crest.go", "ui/partials/nav_crest.go", "modules/home/schema_gen.go", "commands/commands_gen.go"} {
		b, _ := os.ReadFile(f)
		genned[f] = string(b)
	}
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	for f, before := range genned {
		if after, _ := os.ReadFile(f); string(after) != before {
			t.Errorf("the scaffolded %s is not what fletch gen writes:\n%s", f, after)
		}
	}
	if out, errOut, code := runCLI(t, "db", "generate", "--dry-run", "--non-interactive"); code != 0 || !strings.Contains(out, "no schema changes") {
		t.Fatalf("the scaffold's snapshot does not match its schema: exit %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("fletch check of the scaffold: exit %d %s %s", code, out, errOut)
	}
	out, errOut, code = runCLI(t, "ax", "inspect", "schema", "--json")
	if code != 0 || !strings.Contains(out, `"notes"`) {
		t.Fatalf("schema of the scaffold: exit %d %s %s", code, out, errOut)
	}
	exerciseScaffoldUI(t)
	exerciseScaffoldConfig(t, false)
}

// exerciseScaffoldUI checks that the shared UI packages under ui/ are found
// by component inspection and that the home view imports them.
func exerciseScaffoldUI(t *testing.T) {
	t.Helper()
	view, _ := os.ReadFile("modules/home/views/index_crest.go")
	for _, want := range []string{`"example.com/demo/ui/layouts"`, `"example.com/demo/ui/components"`, "Head: crest.ComponentFunc"} {
		if !strings.Contains(string(view), want) {
			t.Errorf("the home view's generated code lacks %s", want)
		}
	}
	if layout, _ := os.ReadFile("ui/layouts/app_crest.go"); !strings.Contains(string(layout), `"example.com/demo/ui/partials"`) {
		t.Errorf("the layout does not use ui/partials:\n%s", layout)
	}
	out, errOut, code := runCLI(t, "inspect", "components", "--props", "--json")
	var comps []ax.ComponentDetail
	if code != 0 || json.Unmarshal([]byte(out), &comps) != nil {
		t.Fatalf("inspect components: exit %d %s\n%s", code, errOut, out)
	}
	byKey := map[string]ax.ComponentDetail{}
	for _, c := range comps {
		byKey[c.Package+"."+c.Name] = c
	}
	for key, tmpl := range map[string]string{
		"example.com/demo/ui/layouts.App":           "ui/layouts/app.crest",
		"example.com/demo/ui/components.Badge":      "ui/components/badge.crest",
		"example.com/demo/ui/partials.Nav":          "ui/partials/nav.crest",
		"example.com/demo/modules/home/views.Index": "modules/home/views/index.crest",
	} {
		if c, ok := byKey[key]; !ok || c.Template != tmpl {
			t.Errorf("component %s = %+v, want template %s", key, c, tmpl)
		}
	}
	var slots []string
	for _, p := range byKey["example.com/demo/ui/layouts.App"].Props {
		slots = append(slots, p.Name)
	}
	if !slices.Contains(slots, "Head") || !slices.Contains(slots, "Scripts") || !slices.Contains(slots, "Children") {
		t.Errorf("layouts.App props = %v, want the Head, Scripts, and Children slots", slots)
	}
}

// exerciseScaffoldStorage drives the storage CLI and AX inspection against
// the scaffold's own disk config.
func exerciseScaffoldStorage(t *testing.T) {
	t.Helper()
	if err := os.WriteFile("hello.txt", []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove("hello.txt")
	if b, _ := os.ReadFile(configFileFor(t)); !strings.Contains(string(b), "dev-local-storage-secret") || !strings.Contains(string(b), "root: storage/uploads") {
		t.Fatalf("scaffold storage config:\n%s", b)
	}
	if out, errOut, code := runCLI(t, "storage", "put", "greetings/hello.txt", "hello.txt"); code != 0 || !strings.Contains(out, "put local:greetings/hello.txt") {
		t.Fatalf("storage put: exit %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "storage", "ls", "greetings/", "--json"); code != 0 || !strings.Contains(out, "greetings/hello.txt") {
		t.Fatalf("storage ls: exit %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "storage", "sign", "greetings/hello.txt"); code != 0 || !strings.HasPrefix(out, "http://localhost:3000/_fletch/storage/local/greetings/hello.txt?") {
		t.Fatalf("storage sign: exit %d %s %s", code, out, errOut)
	}
	if _, errOut, code := runCLI(t, "storage", "rm", "greetings/hello.txt"); code != 0 {
		t.Fatalf("storage rm: exit %d %s", code, errOut)
	}
	out, errOut, code := runCLI(t, "ax", "inspect", "storage", "--json")
	var st ax.StorageInspect
	if code != 0 || json.Unmarshal([]byte(out), &st) != nil || st.Source != "app" || st.Default != "local" || len(st.Disks) != 1 {
		t.Fatalf("ax inspect storage: exit %d %s\n%s", code, errOut, out)
	}
	d := st.Disks[0]
	if d.Provider != "storage.signed" || d.Settings["secret"] != "[redacted]" || !slices.Contains(d.Capabilities, "upload_signer") || strings.Contains(out, "dev-local-storage-secret") {
		t.Fatalf("scaffold disk = %+v\n%s", d, out)
	}
}

func configFileFor(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat("config/storage.yaml"); err == nil {
		return "config/storage.yaml"
	}
	return "config/app.yaml"
}

// unsetEnv removes k for the test: an empty value would still count as set.
func unsetEnv(t *testing.T, k string) {
	t.Helper()
	old, had := os.LookupEnv(k)
	os.Unsetenv(k)
	t.Cleanup(func() {
		if had {
			os.Setenv(k, old)
		} else {
			os.Unsetenv(k)
		}
	})
}

// exerciseScaffoldConfig runs the config and credentials commands in the
// scaffolded app that is the working directory.
func exerciseScaffoldConfig(t *testing.T, single bool) {
	t.Helper()
	for _, k := range []string{"APP_ENV", "FLETCH_ENV", "APP_URL", "DATABASE_URL", "MAIL_PASSWORD", "FLETCH_MASTER_KEY"} {
		unsetEnv(t, k)
	}
	for _, f := range []string{"config/database.yaml", "config/mail.yaml", "config/storage.yaml"} {
		_, err := os.Stat(f)
		if single == (err == nil) {
			t.Errorf("%s present = %v, want %v", f, err == nil, !single)
		}
	}
	gi, _ := os.ReadFile(".gitignore")
	for _, want := range []string{"config/master.key", "config/credentials/*.key", ".env.local", ".env.*.local"} {
		if !strings.Contains(string(gi), want+"\n") {
			t.Errorf(".gitignore lacks %q:\n%s", want, gi)
		}
	}
	out, errOut, code := runCLI(t, "config", "show", "--json")
	if code != 0 {
		t.Fatalf("config show: exit %d %s %s", code, out, errOut)
	}
	var shown struct {
		Env     string
		Via     string
		Entries []struct {
			Path, Value, Source string
			Secret              bool
		}
	}
	if err := json.Unmarshal([]byte(out), &shown); err != nil || shown.Via != "app" || shown.Env != "development" {
		t.Fatalf("config show --json: %v %+v\n%s", err, shown, out)
	}
	type shownEntry struct{ value, source string }
	byPath := map[string]shownEntry{}
	for _, e := range shown.Entries {
		byPath[e.Path] = shownEntry{e.Value, e.Source}
	}
	for path, want := range map[string]shownEntry{
		"app.name":              {"demo-or-solo", "yaml:config/app.yaml"},
		"database.url":          {"[REDACTED]", "yaml:config/"},
		"database.auto_migrate": {"true", "yaml:config/"},
		"mail.from":             {"hello@localhost", "yaml:config/"},
		"mail.password":         {"", ""},
	} {
		got := byPath[path]
		if path == "app.name" {
			want.value = got.value
			if got.value != "demo" && got.value != "solo" {
				t.Errorf("app.name = %q", got.value)
			}
		}
		if got.value != want.value || !strings.HasPrefix(got.source, want.source) {
			t.Errorf("%s = %+v, want value %q from %q", path, got, want.value, want.source)
		}
	}
	if out, errOut, code := runCLI(t, "config", "check"); code != 0 || !strings.Contains(out, "typed config validated by the app") {
		t.Fatalf("config check: exit %d %s %s", code, out, errOut)
	}
	if _, errOut, code := runCLI(t, "config", "check", "--env", "production"); code != 1 || !strings.Contains(errOut, "APP_URL") {
		t.Fatalf("config check --env production without APP_URL: exit %d %s", code, errOut)
	}
	t.Setenv("APP_URL", "https://demo.example.com")
	if _, errOut, code := runCLI(t, "config", "check", "--env", "production"); code != 1 || !strings.Contains(errOut, "STORAGE_SIGNING_KEY") {
		t.Fatalf("config check --env production with the public dev signing secret: exit %d %s", code, errOut)
	}
	t.Setenv("STORAGE_SIGNING_KEY", "0123456789abcdef0123456789abcdef")
	if out, errOut, code := runCLI(t, "config", "check", "--env", "production"); code != 0 {
		t.Fatalf("config check --env production: exit %d %s %s", code, out, errOut)
	}
	unsetEnv(t, "APP_URL")
	unsetEnv(t, "STORAGE_SIGNING_KEY")
	exerciseScaffoldStorage(t)

	ex, errOut, code := runCLI(t, "config", "env-example")
	if code != 0 {
		t.Fatalf("env-example: exit %d %s", code, errOut)
	}
	for _, want := range []string{"APP_NAME=", "APP_URL=http://localhost:3000\n", "# secret\nDATABASE_URL=\n", "# secret\nMAIL_PASSWORD=\n", "MAIL_FROM=hello@localhost\n", "DATABASE_AUTO_MIGRATE=true\n"} {
		if !strings.Contains(ex, want) {
			t.Errorf("env-example lacks %q:\n%s", want, ex)
		}
	}

	if out, errOut, code := runCLI(t, "credentials", "init"); code != 0 {
		t.Fatalf("credentials init: exit %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "credentials", "edit", "--set", "mail.password=hunter2-"+rawSecrets); code != 0 {
		t.Fatalf("credentials edit: exit %d %s %s", code, out, errOut)
	}
	if got, _, _ := runCLI(t, "credentials", "show", "--get", "mail.password"); got != "hunter2-"+rawSecrets+"\n" {
		t.Errorf("credentials show --get = %q", got)
	}
	out, errOut, code = runCLI(t, "config", "show")
	if code != 0 || strings.Contains(out, rawSecrets) || !strings.Contains(out, "credentials:config/credentials.yaml.enc") {
		t.Fatalf("config show with credentials: exit %d %s\n%s", code, errOut, out)
	}
	if out, errOut, code := runCLI(t, "ax", "inspect", "config", "--json"); code != 0 || strings.Contains(out, rawSecrets) || !strings.Contains(out, `"mail.password"`) {
		t.Fatalf("ax inspect config --json: exit %d %s\n%s", code, errOut, out)
	}
	if out, _, code := runCLI(t, "ax", "inspect", "--json"); code != 0 || strings.Contains(out, rawSecrets) {
		t.Fatalf("ax inspect --json leaks or fails: exit %d", code)
	}
	if out, errOut, code := runCLI(t, "config", "env-example", "--write"); code != 0 || !strings.Contains(out, "wrote .env.example") {
		t.Fatalf("env-example --write: exit %d %s %s", code, out, errOut)
	}
	if b, _ := os.ReadFile(".env.example"); strings.Contains(string(b), rawSecrets) {
		t.Fatal(".env.example holds a secret")
	}
}

func TestNewSingleConfigScaffoldBuildsAndBoots(t *testing.T) {
	root := scaffoldRoot(t)
	dir := filepath.Join(t.TempDir(), "solo")
	if out, errOut, code := runCLI(t, "new", "solo", "--dir", dir, "--module", "example.com/solo", "--fletch-path", root, "--single-config"); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	for _, f := range []string{"config/app.yaml", "config/config.go", "config/environments/production.yaml"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	app, _ := os.ReadFile(filepath.Join(dir, "config/app.yaml"))
	for _, want := range []string{"\napp:\n", "\ndatabase:\n", "\nmail:\n", "name: solo"} {
		if !strings.Contains(string(app), want) {
			t.Errorf("single config/app.yaml lacks %q:\n%s", want, app)
		}
	}
	man, err := readScaffoldManifest(dir)
	if err != nil || !man.SingleConfig {
		t.Fatalf("manifest: %v %+v", err, man)
	}
	if _, ok := man.Files["config/database.yaml"]; ok {
		t.Error("the manifest tracks config/database.yaml of a single-config app")
	}
	goIn(t, dir, "build", "./...")
	goIn(t, dir, "vet", "./...")
	out := goIn(t, dir, "test", "-count=1", "./...")
	if !strings.Contains(out, "ok  \texample.com/solo/tests") {
		t.Fatalf("scaffold tests did not run:\n%s", out)
	}
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=readonly")
	exerciseScaffoldConfig(t, true)
}

func TestNewDefaultsAndRefusals(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, errOut, code := runCLI(t, "new", "blog"); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	mod, _ := os.ReadFile("blog/go.mod")
	if !strings.HasPrefix(string(mod), "module blog\n") || strings.Contains(string(mod), "replace") {
		t.Fatalf("default go.mod:\n%s", mod)
	}
	if _, err := os.Stat("blog/main.go"); err != nil {
		t.Fatal(err)
	}
	if _, errOut, code := runCLI(t, "new", "blog"); code != 1 || !strings.Contains(errOut, "not empty") {
		t.Fatalf("existing dir: exit %d %s", code, errOut)
	}
	for _, bad := range []string{"Blog", "./Blog", "my app", "1app"} {
		if _, _, code := runCLI(t, "new", bad); code != 2 {
			t.Errorf("name %q: exit %d, want 2", bad, code)
		}
	}
	if _, errOut, code := runCLI(t, "new", "x", "--fletch-path", t.TempDir()); code != 1 || !strings.Contains(errOut, "not a Fletch checkout") {
		t.Fatalf("bad --fletch-path: exit %d %s", code, errOut)
	}
}

func TestNewInfersTheNameFromAPath(t *testing.T) {
	root := scaffoldRoot(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "my-app")
	out, errOut, code := runCLI(t, "new", path, "--fletch-path", root)
	if code != 0 || !strings.Contains(out, "next: cd "+filepath.ToSlash(path)+" && fletch dev") || !strings.Contains(out, "go test ./...") {
		t.Fatalf("new %s: exit %d %q %q", path, code, out, errOut)
	}
	for _, f := range []string{"go.mod", "AGENTS.md", ".mcp.json"} {
		if _, err := os.Stat(filepath.Join(path, f)); err != nil {
			t.Errorf("fletch new did not write %s", f)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(path, "go.mod")); !strings.HasPrefix(string(b), "module my-app\n") {
		t.Errorf("go.mod = %q", b)
	}
	_, errOut, code = runCLI(t, "new", filepath.Join(dir, "Bad_Name"))
	if code != 2 || !strings.Contains(errOut, "--dir") {
		t.Errorf("bad path name: exit %d %q", code, errOut)
	}
}

func TestScaffoldModulesMatchImports(t *testing.T) {
	subs, err := discoverFletchSubmodules(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	mods := []string{fletchModule}
	for _, s := range subs {
		mods = append(mods, s.Module)
	}
	for _, m := range []string{"", "agent", "anthropic", "bedrock", "converse", "gemini", "live", "mcp", "nock", "obs", "openai", "vertex"} {
		mods = append(mods, strings.TrimSuffix(aikitModule+"/"+m, "/"))
	}
	importRE := regexp.MustCompile(`"(github\.com/fletchhq/(?:fletch|aikit)(?:/[^"]*)?)"`)
	want := map[string]bool{}
	agentWant := map[string]bool{}
	for _, single := range []bool{false, true} {
		for _, js := range jsModes {
			for _, f := range scaffoldTemplatesWith(scaffoldVariant{single: single, js: js, template: "agent"}) {
				if !strings.HasSuffix(f.path, ".go") {
					continue
				}
				for _, m := range importRE.FindAllStringSubmatch(f.content, -1) {
					owner := ""
					for _, mod := range mods {
						if (m[1] == mod || strings.HasPrefix(m[1], mod+"/")) && len(mod) > len(owner) {
							owner = mod
						}
					}
					agentWant[owner] = true
				}
			}
			for _, f := range scaffoldTemplatesWith(scaffoldVariant{single: single, js: js}) {
				if !strings.HasSuffix(f.path, ".go") {
					continue
				}
				for _, m := range importRE.FindAllStringSubmatch(f.content, -1) {
					owner := ""
					for _, mod := range mods {
						if (m[1] == mod || strings.HasPrefix(m[1], mod+"/")) && len(mod) > len(owner) {
							owner = mod
						}
					}
					want[owner] = true
				}
			}
		}
	}
	got := map[string]bool{}
	for _, m := range scaffoldModules {
		got[m] = true
	}
	if !maps.Equal(got, want) {
		t.Errorf("scaffoldModules = %v, the scaffold imports from %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
	}
	for m := range want {
		delete(agentWant, m)
	}
	agentGot := map[string]bool{}
	for _, m := range scaffoldAgentModules {
		agentGot[m] = true
	}
	if !maps.Equal(agentGot, agentWant) {
		t.Errorf("scaffoldAgentModules = %v, the agent template adds imports from %v", slices.Sorted(maps.Keys(agentGot)), slices.Sorted(maps.Keys(agentWant)))
	}
}

func TestNewGoModRequiresRelease(t *testing.T) {
	mod, _, err := scaffoldGoMod("example.com/demo", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(mod, "replace") || strings.Contains(mod, "v0.0.0") {
		t.Errorf("go.mod has a replace or v0.0.0:\n%s", mod)
	}
	for _, m := range scaffoldModules {
		if !strings.Contains(mod, "\t"+m+" v"+fletch.Version+"\n") {
			t.Errorf("go.mod does not require %s v%s:\n%s", m, fletch.Version, mod)
		}
	}
}
