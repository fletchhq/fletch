package main

import (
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

func TestNewScaffoldsABuildableTestableApp(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "demo")
	out, errOut, code := runCLI(t, "new", "demo", "--dir", dir, "--module", "example.com/demo", "--fletch-path", root)
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	for _, f := range []string{
		"go.mod", "go.sum", "fletch.plugins.go", ".gitignore", "cmd/demo/main.go", "app/app.go", "app/app_test.go",
		"app/pages/home.go", "app/pages/home.crest", "app/pages/home_crest.go", "db/migrations/0001_init.sql", "assets/css/app.css",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "fletch.plugins.go")); !strings.HasPrefix(string(b), "//go:build fletchbuild") {
		t.Errorf("fletch.plugins.go is not build-tagged:\n%s", b)
	}
	mod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	for _, want := range []string{"module example.com/demo", "github.com/fletchhq/fletch => " + filepath.ToSlash(root), "github.com/fletchhq/fletch/quiver/goqite => " + filepath.ToSlash(root) + "/quiver/goqite"} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, mod)
		}
	}

	goIn(t, dir, "build", "./...")
	goIn(t, dir, "vet", "./...")
	if out := goIn(t, dir, "test", "-count=1", "./..."); !strings.Contains(out, "ok  \texample.com/demo/app") {
		t.Fatalf("scaffold tests did not run:\n%s", out)
	}

	t.Chdir(dir)
	before, _ := os.ReadFile("app/pages/home_crest.go")
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	if after, _ := os.ReadFile("app/pages/home_crest.go"); string(after) != string(before) {
		t.Fatalf("the scaffolded home_crest.go is not what fletch gen writes:\n%s", after)
	}
	out, errOut, code = runCLI(t, "inspect", "schema", "--json")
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
	if _, err := os.Stat("blog/cmd/blog/main.go"); err != nil {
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
