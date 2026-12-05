package alpine_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
	"github.com/fletchhq/fletch/elements/alpine"
)

func compile(t *testing.T, crest string) *compiler.Output {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"views/page.go":    "package views\n\ntype Page struct{}\n",
		"views/page.crest": crest,
	}
	for name, src := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := compiler.New(
		compiler.WithPlugins(alpine.Element()),
		compiler.WithSink(plugin.DirSink(filepath.Join(dir, "out"), "/assets")),
		compiler.WithCache(plugin.FileCache(filepath.Join(dir, "cache"))),
	)
	outs, err := c.CompileDir(context.Background(), filepath.Join(dir, "views"))
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 1 {
		t.Fatalf("outputs = %d", len(outs))
	}
	return outs[0]
}

func TestAlpineCompilesToRuntimeCall(t *testing.T) {
	out := compile(t, `<head><f:alpine /><f:alpine mode="standard" /><f:alpine mode="csp" /></head>`+"\n")
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	code := string(out.Code)
	for _, want := range []string{
		`"github.com/fletchhq/fletch/elements/alpine/rt"`,
		`alpinert.Tags("")`,
		`alpinert.Tags("standard")`,
		`alpinert.Tags("csp")`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
}

func TestAlpineRejectsUnknownAndDynamicMode(t *testing.T) {
	for _, src := range []string{`<f:alpine mode="eval" />`, `<f:alpine mode={p.Mode} />`, `<f:alpine defer />`} {
		out := compile(t, src+"\n")
		if !compiler.HasErrors(out.Diagnostics) {
			t.Errorf("%s compiled: %s", src, out.Code)
		}
	}
}

func TestUnregisteredAlpineNamesItsPlugin(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "page.go"), []byte("package views\n\ntype Page struct{}\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "page.crest"), []byte("<f:alpine />\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	outs, err := compiler.New(compiler.WithCache(plugin.FileCache(filepath.Join(dir, "cache")))).CompileDir(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var msgs []string
	for _, d := range outs[0].Diagnostics {
		msgs = append(msgs, d.Message)
	}
	if !strings.Contains(strings.Join(msgs, "\n"), "github.com/fletchhq/fletch/elements/alpine") {
		t.Fatalf("diagnostics: %v", msgs)
	}
}

func TestSpec(t *testing.T) {
	s := alpine.Element().Spec()
	if s.Tag != "f:alpine" || s.Mode != plugin.StaticOnly || len(s.Attrs) != 1 || s.Attrs[0].Name != "mode" || len(s.Attrs[0].Enum) != 2 {
		t.Fatalf("%+v", s)
	}
}
