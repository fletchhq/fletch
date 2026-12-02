package csrf_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
	"github.com/fletchhq/fletch/elements/csrf"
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
		compiler.WithPlugins(csrf.Element()),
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

func TestCSRFCompilesToRuntimeCall(t *testing.T) {
	out := compile(t, `<form method="post"><f:csrf /><f:csrf name="tok" /></form>`+"\n")
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	code := string(out.Code)
	for _, want := range []string{
		`"github.com/fletchhq/fletch/elements/csrf/rt"`,
		`csrfrt.Field("_csrf")`,
		`csrfrt.Field("tok")`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
}

func TestCSRFRejectsDynamicAndEmptyName(t *testing.T) {
	out := compile(t, "<f:csrf name={p.Name} />\n")
	if len(out.Diagnostics) != 1 || out.Diagnostics[0].Code != "W0332" {
		t.Fatalf("dynamic: %+v", out.Diagnostics)
	}
	out = compile(t, `<f:csrf name="" />`+"\n")
	if len(out.Diagnostics) != 1 || out.Diagnostics[0].Code != "W0340" {
		t.Fatalf("empty: %+v", out.Diagnostics)
	}
}

func TestSpec(t *testing.T) {
	s := csrf.Element().Spec()
	if s.Tag != "f:csrf" || s.Version == "" || len(s.Attrs) != 1 || s.Attrs[0].Default != "_csrf" {
		t.Fatalf("%+v", s)
	}
}
