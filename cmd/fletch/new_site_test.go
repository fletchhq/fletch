package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewSiteScaffold(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "mysite")
	out, errOut, code := runCLI(t, "new", "mysite", "--dir", dir, "--module", "example.com/mysite", "--site")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if !strings.Contains(out, "created") || !strings.Contains(out, "fletch export") {
		t.Errorf("output = %q", out)
	}
	for _, f := range []string{
		"go.mod", "main.go", ".gitignore",
		"bootstrap/app.go", "bootstrap/static.go",
		"content/content.go", "content/docs/getting-started.md",
		"modules/site/module.go", "modules/site/routes.go", "modules/site/handlers.go",
		"modules/site/views/home.crest", "modules/site/views/home_crest.go",
		"modules/site/views/not_found.crest", "modules/site/views/not_found_crest.go",
		"ui/layouts/site.crest", "ui/layouts/site_crest.go",
		"public/site.css", "tests/site_test.go", ".fletch/scaffold.json",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	for _, f := range []string{"config/app.yaml", "database/migrations", "modules/home", "bootstrap/assets.go"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err == nil {
			t.Errorf("a site has no %s", f)
		}
	}
	mod, _ := os.ReadFile(filepath.Join(dir, "go.mod"))
	for _, want := range []string{"module example.com/mysite", "github.com/fletchhq/static v", "github.com/fletchhq/static/content v"} {
		if !strings.Contains(string(mod), want) {
			t.Errorf("go.mod lacks %q:\n%s", want, mod)
		}
	}
	if strings.Contains(string(mod), "nock") {
		t.Errorf("a site needs no database module:\n%s", mod)
	}
	static, _ := os.ReadFile(filepath.Join(dir, "bootstrap", "static.go"))
	if !strings.Contains(string(static), "static.New(app") {
		t.Errorf("bootstrap/static.go does not wire static.New:\n%s", static)
	}
	app, _ := os.ReadFile(filepath.Join(dir, "bootstrap", "app.go"))
	if !strings.Contains(string(app), "app.Command(Static(app, docs).Commands()...)") {
		t.Errorf("bootstrap/app.go does not register the export and preview commands:\n%s", app)
	}
	for _, f := range []string{"main.go", "bootstrap/app.go", "modules/site/handlers.go", "modules/site/views/home_crest.go", "ui/layouts/site_crest.go", "tests/site_test.go"} {
		b, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f)))
		if strings.Contains(string(b), "{{") {
			t.Errorf("%s has an unfilled placeholder", f)
		}
	}
	m, err := readScaffoldManifest(dir)
	if err != nil || m.Template != siteTemplate {
		t.Fatalf("manifest template = %q, %v", m.Template, err)
	}
}

func TestNewSiteRefusals(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, args := range [][]string{
		{"--template", "agent"},
		{"--single-config"},
		{"--js", "vite"},
	} {
		_, errOut, code := runCLI(t, append([]string{"new", "x", "--site"}, args...)...)
		if code != 2 || !strings.Contains(errOut, "--site cannot be combined") {
			t.Errorf("new x --site %v: exit %d %q", args, code, errOut)
		}
		if _, err := os.Stat("x"); err == nil {
			t.Fatalf("new x --site %v wrote files", args)
		}
	}
}
