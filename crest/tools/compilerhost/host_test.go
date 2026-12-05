package compilerhost

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

const shotsGo = `package shots

import (
	"context"
	"html"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

type codeShot struct{}

func CodeShot() plugin.ElementPlugin { return codeShot{} }

func (codeShot) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag: "CodeShot", Description: "Code snippet.", RawBody: true, Mode: plugin.StaticOnly, Version: "1",
		Attrs: []plugin.AttrSpec{{Name: "lang", Type: plugin.String, Required: true}},
	}
}

func (codeShot) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	return plugin.Result{HTML: "<pre class=\"shot\">" + html.EscapeString(plugin.Dedent(el.RawBody)) + "</pre>"}, nil
}
`

const pluginsGo = `//go:build crestbuild

package main

import (
	"example.com/app/shots"
	"github.com/fletchhq/fletch/crest/tools/compilerhost"
)

func main() { compilerhost.Main(compilerhost.Elements(shots.CodeShot())) }
`

func fixture(t *testing.T) string {
	t.Helper()
	tools, _ := filepath.Abs("..")
	crest, _ := filepath.Abs("../..")
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/fletchhq/fletch/crest v0.3.0\n\tgithub.com/fletchhq/fletch/crest/tools v0.3.0\n)\n\n" +
			"replace github.com/fletchhq/fletch/crest => " + crest + "\n\nreplace github.com/fletchhq/fletch/crest/tools => " + tools + "\n",
		"crest.plugins.go": pluginsGo,
		"shots/shots.go":   shotsGo,
		"views/page.go":    "package views\n\ntype Page struct{ Title string }\n",
		"views/page.crest": "<h1>{p.Title}</h1>\n<CodeShot lang=\"go\">\n\tif a < b { return \"{x}\" }\n</CodeShot>\n",
	}
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func run(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out)
}

// TestCrestbuildCompilerBinary builds a crest.plugins.go the way the CLI
// does and drives the resulting binary.
func TestCrestbuildCompilerBinary(t *testing.T) {
	dir := fixture(t)
	bin := filepath.Join(dir, ".crest", "bin", "compiler")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	run(t, dir, "go", "build", "-tags", "crestbuild", "-o", bin, "./crest.plugins.go")

	var specs []struct {
		Tag     string `json:"tag"`
		RawBody bool   `json:"raw_body"`
		Mode    string `json:"mode"`
		Attrs   []struct {
			Name string `json:"name"`
		} `json:"attrs"`
	}
	out := run(t, dir, bin, "describe", "--json")
	if err := json.Unmarshal([]byte(out), &specs); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(specs) != 1 || specs[0].Tag != "CodeShot" || !specs[0].RawBody || specs[0].Mode != "static_only" || specs[0].Attrs[0].Name != "lang" {
		t.Fatalf("specs = %+v", specs)
	}

	run(t, dir, bin, "compile", "./...")
	code, err := os.ReadFile(filepath.Join(dir, "views", "page_crest.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(code, []byte(`<pre class=\"shot\">if a &lt; b { return &#34;{x}&#34; }</pre>`)) {
		t.Fatalf("raw body not rendered by the plugin:\n%s", code)
	}
	run(t, dir, "go", "vet", "./...")
}

func TestRunInProcess(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := Run(context.Background(), []string{"describe", "--json"}, &out, &errOut, Elements(stub{})); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	if !strings.Contains(out.String(), `"tag": "x:"`) || !strings.Contains(out.String(), `"prefix": true`) {
		t.Fatalf("describe:\n%s", out.String())
	}

	dir := fixture(t)
	out.Reset()
	t.Chdir(dir)
	code := Run(context.Background(), []string{"check", "--json", "./views"}, &out, &errOut)
	if code != 1 || !strings.Contains(out.String(), `"code": "W0300"`) && !strings.Contains(out.String(), `"code": "W0301"`) {
		t.Fatalf("check without the plugin should fail on the unparsed body: exit %d\n%s", code, out.String())
	}
}

type stub struct{}

func (stub) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{Tag: "x:", Prefix: true, Version: "1"}
}
func (stub) Build(context.Context, *plugin.BuildContext, *ast.Element) (plugin.Result, error) {
	return plugin.Result{HTML: "x"}, nil
}
