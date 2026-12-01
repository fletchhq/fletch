package icon_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
	"github.com/fletchhq/fletch/elements/icon"
)

const checkSVG = `<?xml version="1.0"?>
<!-- lucide check -->
<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" class="lucide"><path d="M20 6 9 17l-5-5"/></svg>
`

func compile(t *testing.T, crest string) *compiler.Output {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"assets/icons/lucide/check.svg": checkSVG,
		"views/page.go":                 "package views\n\ntype Page struct{ Icon string }\n",
		"views/page.crest":              crest,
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
		compiler.WithPlugins(icon.Element(icon.WithDir(filepath.Join(dir, "assets", "icons")))),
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

func TestIconInlinesSVG(t *testing.T) {
	out := compile(t, `<button><f:icon name="lucide:check" class="ok" /><f:icon name="lucide:check" size="16" /></button>`+"\n")
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	code := string(out.Code)
	for _, want := range []string{
		`<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 24 24\" fill=\"none\" stroke=\"currentColor\" width=\"20\" height=\"20\" class=\"ok\" aria-hidden=\"true\"><path d=\"M20 6 9 17l-5-5\"/></svg>`,
		`width=\"16\" height=\"16\" aria-hidden=\"true\"><path`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
	if strings.Contains(code, "<?xml") || strings.Contains(code, "lucide check") || strings.Contains(code, `class=\"lucide\"`) {
		t.Errorf("prolog, comment, or original class leaked:\n%s", code)
	}
}

func TestIconRejectsDynamicName(t *testing.T) {
	out := compile(t, "<f:icon name={p.Icon} />\n")
	if len(out.Diagnostics) != 1 || out.Diagnostics[0].Code != "W0332" || out.Code != nil {
		t.Fatalf("want one W0332 and no code, got %+v", out.Diagnostics)
	}
}

func TestIconUnknownOrInvalidName(t *testing.T) {
	for _, name := range []string{"lucide:missing", "../secret", "Lucide:Check"} {
		out := compile(t, `<f:icon name="`+name+`" />`+"\n")
		if len(out.Diagnostics) != 1 || out.Diagnostics[0].Code != "W0340" {
			t.Errorf("%s: want one W0340, got %+v", name, out.Diagnostics)
		}
	}
}
