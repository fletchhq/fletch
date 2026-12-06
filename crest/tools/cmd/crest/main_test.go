package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func crest(t *testing.T, bin, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("crest %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

const shot = `package shots

import (
	"context"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

type shot struct{}

func New() plugin.ElementPlugin { return shot{} }

func (shot) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{Tag: "Shot", RawBody: true, Version: "VERSION"}
}

func (shot) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	return plugin.Result{HTML: "<pre>shot</pre>"}, nil
}
`

func TestCLIBuildsAndCachesPluginCompiler(t *testing.T) {
	tools, _ := filepath.Abs("../..")
	crestDir, _ := filepath.Abs("../../..")
	bin := filepath.Join(t.TempDir(), "crest")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}

	dir := t.TempDir()
	write(t, dir, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/fletchhq/fletch/crest v0.4.0\n\tgithub.com/fletchhq/fletch/crest/tools v0.4.0\n)\n\n" +
			"replace github.com/fletchhq/fletch/crest => " + crestDir + "\n\nreplace github.com/fletchhq/fletch/crest/tools => " + tools + "\n",
		"crest.plugins.go": "//go:build crestbuild\n\npackage main\n\nimport (\n\t\"example.com/app/shots\"\n\t\"github.com/fletchhq/fletch/crest/tools/compilerhost\"\n)\n\nfunc main() { compilerhost.Main(compilerhost.Elements(shots.New())) }\n",
		"shots/shots.go":   strings.Replace(shot, "VERSION", "1", 1),
		"views/page.go":    "package views\n\ntype Page struct{}\n",
		"views/page.crest": "<Shot>{not parsed}</Shot>\n",
	})

	if out := crest(t, bin, dir, "describe", "--json"); !strings.Contains(out, `"tag": "Shot"`) || !strings.Contains(out, `"version": "1"`) {
		t.Fatalf("describe:\n%s", out)
	}
	compiler := filepath.Join(dir, ".crest", "bin", "compiler")
	first, err := os.Stat(compiler)
	if err != nil {
		t.Fatal(err)
	}

	if out := crest(t, bin, dir, "check", "--json", "./views"); strings.TrimSpace(out) != "[]" {
		t.Fatalf("check:\n%s", out)
	}
	if again, _ := os.Stat(compiler); !again.ModTime().Equal(first.ModTime()) {
		t.Fatal("unchanged inputs rebuilt the compiler")
	}

	time.Sleep(10 * time.Millisecond)
	write(t, dir, map[string]string{"shots/shots.go": strings.Replace(shot, "VERSION", "2", 1)})
	if out := crest(t, bin, dir, "describe", "--json"); !strings.Contains(out, `"version": "2"`) {
		t.Fatalf("editing an in-module plugin package did not rebuild the compiler:\n%s", out)
	}

	crest(t, bin, dir, "gen", "./views")
	code, err := os.ReadFile(filepath.Join(dir, "views", "page_crest.go"))
	if err != nil || !strings.Contains(string(code), "<pre>shot</pre>") {
		t.Fatalf("gen: %v\n%s", err, code)
	}
}
