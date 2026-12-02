package markdown_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
	"github.com/fletchhq/fletch/elements/markdown"
)

func compile(t *testing.T, dir, crest string) *compiler.Output {
	t.Helper()
	files := map[string]string{
		"views/page.go":    "package views\n\ntype Page struct{ Body string }\n",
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
		compiler.WithPlugins(markdown.Element()),
		compiler.WithCache(plugin.FileCache(filepath.Join(dir, "cache"))),
	)
	outs, err := c.CompileDir(context.Background(), filepath.Join(dir, "views"))
	if err != nil {
		t.Fatal(err)
	}
	return outs[0]
}

func TestMarkdownCompilesStatically(t *testing.T) {
	dir := t.TempDir()
	src := "<article>\n  <f:markdown>\n    # Notes for {p.Body}\n\n    Text with <b>tags</b> and a [link](https://fletch.dev).\n\n    ```go\n    if x { return }\n    ```\n  </f:markdown>\n</article>\n"
	out := compile(t, dir, src)
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	code := string(out.Code)
	for _, want := range []string{
		`<h1>Notes for {p.Body}</h1>`,
		`<p>Text with &lt;b&gt;tags&lt;/b&gt; and a <a href=\"https://fletch.dev\">link</a>.</p>`,
		`<pre><code class=\"language-go\">if x { return }\n</code></pre>`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
	if strings.Contains(code, "p.Body)") {
		t.Errorf("the raw body was compiled as template syntax:\n%s", code)
	}
	entries, _ := os.ReadDir(filepath.Join(dir, "cache"))
	if len(entries) == 0 {
		t.Error("the rendered HTML was not stored in the build cache")
	}
}

func TestMarkdownIsStaticOnly(t *testing.T) {
	spec := markdown.Element().Spec()
	if spec.Tag != "f:markdown" || !spec.RawBody || spec.Mode != plugin.StaticOnly || len(spec.Attrs) != 0 {
		t.Fatalf("spec = %+v", spec)
	}
	out := compile(t, t.TempDir(), "<f:markdown src={p.Body}></f:markdown>\n")
	if len(out.Diagnostics) != 1 || out.Diagnostics[0].Code != "W0331" {
		t.Fatalf("want W0331 for an attribute, got %+v", out.Diagnostics)
	}
	if out := compile(t, t.TempDir(), "<div><f:markdown>\n</f:markdown></div>\n"); compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("empty body: %+v", out.Diagnostics)
	}
}
