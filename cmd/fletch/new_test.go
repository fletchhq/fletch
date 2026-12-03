package main

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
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
		"bootstrap/app.go", "bootstrap/assets.go", "config/config.go", "commands/hello.go", "commands/commands_gen.go",
		"modules/home/module.go", "modules/home/routes.go", "modules/home/handlers.go", "modules/home/service.go",
		"modules/home/schema.go", "modules/home/schema_gen.go", "modules/home/module_test.go",
		"modules/home/views/index.crest", "modules/home/views/index.go", "modules/home/views/index_crest.go",
		"layouts/app.crest", "ui/badge.crest", "resources/css/app.css", "resources/js/app.js",
		"database/seeders/seeders.go", "database/migrations/snapshot.json", "database/migrations/20260101000000_create_notes.sql",
		"public/.gitkeep", "storage/.gitkeep", "tests/app_test.go",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	for _, banned := range []string{"internal", "cmd", "tools", "app", "db", "assets"} {
		if _, err := os.Stat(filepath.Join(dir, banned)); err == nil {
			t.Errorf("the scaffold must not have %s/", banned)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "fletch.plugins.go")); !strings.HasPrefix(string(b), "//go:build fletchbuild") {
		t.Errorf("fletch.plugins.go is not build-tagged:\n%s", b)
	}
	mod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	for _, want := range []string{"module example.com/demo", "github.com/fletchhq/fletch => " + filepath.ToSlash(root), "github.com/fletchhq/fletch/quiver/goqite => " + filepath.ToSlash(root) + "/quiver/goqite", "github.com/fletchhq/fletch/nock/sqlite => " + filepath.ToSlash(root) + "/nock/sqlite", "github.com/fletchhq/fletch/data/postgres => " + filepath.ToSlash(root) + "/data/postgres"} {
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
	for _, f := range []string{"modules/home/views/index_crest.go", "layouts/app_crest.go", "ui/badge_crest.go", "modules/home/schema_gen.go", "commands/commands_gen.go"} {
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
	for _, bad := range []string{"Blog", "../x", "my app", "1app"} {
		if _, _, code := runCLI(t, "new", bad); code != 2 {
			t.Errorf("name %q: exit %d, want 2", bad, code)
		}
	}
	if _, errOut, code := runCLI(t, "new", "x", "--fletch-path", t.TempDir()); code != 1 || !strings.Contains(errOut, "not a Fletch checkout") {
		t.Fatalf("bad --fletch-path: exit %d %s", code, errOut)
	}
}
