package compilerhost

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

type emitter struct{ runs *atomic.Int32 }

func (emitter) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{Tag: "Shot", Mode: plugin.StaticOnly, Version: "1"}
}

func (e emitter) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	data := []byte("png bytes")
	if e.runs != nil {
		data = append(data, byte(e.runs.Add(1)))
	}
	ref, err := bc.Sink.Emit(ctx, "shot", "png", data)
	if err != nil {
		return plugin.Result{}, err
	}
	return plugin.Result{Assets: []plugin.AssetRef{ref}, Crest: []ast.Node{ast.Elem("img", ast.ExprAttr("src", ast.AssetCall(ref.Logical)))}}, nil
}

func coldFixture(t *testing.T) (views, assets, cache string) {
	t.Helper()

	dir := t.TempDir()
	views = filepath.Join(dir, "views")
	if err := os.MkdirAll(views, 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(views, "page.go"), []byte("package views\n\ntype Page struct{}\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(views, "page.crest"), []byte("<p>\n  <Shot />\n</p>\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	return views, filepath.Join(dir, "assets"), filepath.Join(dir, "cache")
}

func runHost(t *testing.T, p plugin.ElementPlugin, args ...string) (int, []plugin.Diagnostic) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Run(context.Background(), args, &out, &errOut, Elements(p))
	var diags []plugin.Diagnostic
	if strings.Contains(strings.Join(args, " "), "--json") {
		if err := json.Unmarshal(out.Bytes(), &diags); err != nil {
			t.Fatalf("%v: %s %s", err, out.String(), errOut.String())
		}
	}
	return code, diags
}

func TestColdPlugins(t *testing.T) {
	views, assets, cache := coldFixture(t)
	flags := []string{"--assets", assets, "--cache", cache}
	if code, _ := runHost(t, emitter{}, append(append([]string{"compile"}, flags...), views)...); code != 0 {
		t.Fatalf("compile exit %d", code)
	}
	check := append(append([]string{"check", "--json", "--go=false", "--cold-plugins"}, flags...), views)

	if code, diags := runHost(t, emitter{}, check...); code != 0 || len(diags) != 0 {
		t.Fatalf("deterministic plugin: exit %d %+v", code, diags)
	}

	code, diags := runHost(t, emitter{runs: new(atomic.Int32)}, check...)
	if code != 1 || len(diags) != 1 || diags[0].Code != "W0343" || diags[0].Line != 2 || diags[0].Col != 3 || !strings.Contains(diags[0].Message, "two cold builds") {
		t.Fatalf("nondeterministic plugin: exit %d %+v", code, diags)
	}

	files, _ := filepath.Glob(filepath.Join(assets, "shot.*.png"))
	if len(files) != 1 {
		t.Fatalf("committed artifacts = %v", files)
	}
	if err := os.WriteFile(files[0], []byte("edited"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if _, diags := runHost(t, emitter{}, check...); len(diags) != 1 || !strings.Contains(diags[0].Message, "differs from a cold build") {
		t.Fatalf("edited artifact: %+v", diags)
	}
	os.Remove(files[0])
	if _, diags := runHost(t, emitter{}, check...); len(diags) != 1 || !strings.Contains(diags[0].Message, "is not committed") {
		t.Fatalf("missing artifact: %+v", diags)
	}
}
