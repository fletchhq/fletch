package icon_test

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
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
	return compileWith(t, map[string]string{"assets/icons/lucide/check.svg": checkSVG}, crest)
}

func compileWith(t *testing.T, files map[string]string, crest string) *compiler.Output {
	t.Helper()
	dir := t.TempDir()
	if _, ok := files["views/page.go"]; !ok {
		files["views/page.go"] = "package views\n\ntype Page struct {\n\tIcon, Class string\n\tSize int\n\tStroke float64\n}\n"
	}
	files["views/page.crest"] = crest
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
		`<svg xmlns=\"http://www.w3.org/2000/svg\" viewBox=\"0 0 24 24\" fill=\"none\" stroke=\"currentColor\" width=\"20\" height=\"20\" class=\"ok\" aria-hidden=\"true\" focusable=\"false\"><path d=\"M20 6 9 17l-5-5\"/></svg>`,
		`width=\"16\" height=\"16\" aria-hidden=\"true\" focusable=\"false\"><path`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
	if strings.Contains(code, "<?xml") || strings.Contains(code, "lucide check") || strings.Contains(code, `class=\"lucide\"`) {
		t.Errorf("prolog, comment, or original class leaked:\n%s", code)
	}
}

func TestIconDynamicNameRendersFromIconset(t *testing.T) {
	out := compile(t, "<f:icon name={p.Icon} />\n")
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	code := string(out.Code)
	if !strings.Contains(code, `iconset.Icon(p.Icon, iconset.Options{Size: 20})`) || !strings.Contains(code, `"github.com/fletchhq/fletch/elements/icon/iconset"`) {
		t.Fatalf("no iconset.Icon call:\n%s", code)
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

const strokedSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" stroke-width="2" focusable="true"><path d="M1 1"/></svg>`

func TestIconStroke(t *testing.T) {
	for _, tc := range []struct{ attr, want string }{
		{`stroke="1.75"`, `stroke-width=\"1.75\"`},
		{`stroke={2}`, `stroke-width=\"2\"`},
		{`stroke={1.5}`, `stroke-width=\"1.5\"`},
	} {
		out := compileWith(t, map[string]string{"assets/icons/x.svg": strokedSVG}, `<f:icon name="x" `+tc.attr+` />`+"\n")
		if compiler.HasErrors(out.Diagnostics) {
			t.Fatalf("%s: diagnostics %+v", tc.attr, out.Diagnostics)
		}
		code := string(out.Code)
		if strings.Count(code, "stroke-width") != 2 || !strings.Contains(code, tc.want) || strings.Contains(code, "iconset.") {
			t.Errorf("%s: want one inlined %s per copy of the markup:\n%s", tc.attr, tc.want, code)
		}
		if strings.Contains(code, `focusable=\"true\"`) || strings.Count(code, "focusable") != 2 {
			t.Errorf("%s: focusable not replaced:\n%s", tc.attr, code)
		}
	}
	out := compileWith(t, map[string]string{"assets/icons/x.svg": strokedSVG}, `<f:icon name="x" />`+"\n")
	if !strings.Contains(string(out.Code), `stroke-width=\"2\"`) {
		t.Errorf("source stroke-width dropped without a stroke attribute:\n%s", out.Code)
	}
	for _, bad := range []string{`stroke="thick"`, `stroke="-1"`, `stroke="0"`} {
		out := compileWith(t, map[string]string{"assets/icons/x.svg": strokedSVG}, `<f:icon name="x" `+bad+` />`+"\n")
		if len(out.Diagnostics) != 1 || out.Diagnostics[0].Code != "W0340" || !strings.Contains(out.Diagnostics[0].Message, "positive number") {
			t.Errorf("%s: want one W0340, got %+v", bad, out.Diagnostics)
		}
	}
}

func TestIconDynamicPropsKeepBuildTimeSource(t *testing.T) {
	out := compile(t, `<f:icon name="lucide:check" size={p.Size} class={p.Class} stroke={p.Stroke} />`+"\n")
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	code := string(out.Code)
	for _, want := range []string{
		`iconset.Source("<?xml version=\"1.0\"?>`,
		`iconset.Options{Size: iconset.Size(p.Size), Class: p.Class, Stroke: iconset.Stroke(p.Stroke)})`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}

	out = compile(t, `<f:icon name="lucide:check" size={p.Size} stroke="2.5" class="a" />`+"\n")
	if want := `iconset.Options{Size: iconset.Size(p.Size), Class: "a", Stroke: 2.5}`; !strings.Contains(string(out.Code), want) {
		t.Errorf("constant attributes not passed as literals; want %s in\n%s", want, out.Code)
	}

	out = compile(t, `<f:icon name="lucide:missing" size={p.Size} />`+"\n")
	if len(out.Diagnostics) != 1 || out.Diagnostics[0].Code != "W0340" {
		t.Errorf("an unknown constant name with a dynamic size: want one W0340, got %+v", out.Diagnostics)
	}
}

func TestIconDynamicNameWithProps(t *testing.T) {
	out := compile(t, `<f:icon name={p.Icon} size={p.Size} stroke={2} class="c" />`+"\n")
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	if want := `iconset.Icon(p.Icon, iconset.Options{Size: iconset.Size(p.Size), Class: "c", Stroke: 2})`; !strings.Contains(string(out.Code), want) {
		t.Fatalf("want %s in\n%s", want, out.Code)
	}
}

func TestIconSpec(t *testing.T) {
	spec := icon.Element().Spec()
	if spec.Mode != plugin.StaticOrRuntime || len(spec.Attrs) != 4 || spec.Attrs[3].Name != "stroke" || spec.Attrs[3].Type != "float64" {
		t.Fatalf("spec = %+v", spec)
	}
}

const stringPropsGo = "package views\n\ntype Page struct{ Size, Stroke string }\n"

func TestIconStringPropsCompile(t *testing.T) {
	out := compileWith(t, map[string]string{"assets/icons/x.svg": strokedSVG, "views/page.go": stringPropsGo}, `<f:icon name="x" size={p.Size} stroke={p.Stroke} />`+"\n")
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %+v", out.Diagnostics)
	}
	if want := `iconset.Options{Size: iconset.Size(p.Size), Stroke: iconset.Stroke(p.Stroke)}`; !strings.Contains(string(out.Code), want) {
		t.Fatalf("want %s in\n%s", want, out.Code)
	}
	for _, bad := range []string{`size={"16\" onload=\"alert(1)"}`, `stroke={"2\" onclick=\"x"}`} {
		out := compileWith(t, map[string]string{"assets/icons/x.svg": strokedSVG, "views/page.go": stringPropsGo}, `<f:icon name="x" `+bad+` />`+"\n")
		if !compiler.HasErrors(out.Diagnostics) || strings.Contains(string(out.Code), "onload=") || strings.Contains(string(out.Code), "onclick=") {
			t.Errorf("%s: want a build error and no injected attribute, got %+v\n%s", bad, out.Diagnostics, out.Code)
		}
	}
}

// TestIconDynamicPropsBuildAndRender builds the generated Go for string and
// numeric size and stroke fields and renders it, including hostile strings.
func TestIconDynamicPropsBuildAndRender(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a module")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"assets/icons/x.svg": strokedSVG,
		"views/page.go":      stringPropsGo + "\ntype Num struct {\n\tSize   int64\n\tStroke float32\n}\n",
		"views/page.crest":   `<f:icon name="x" size={p.Size} stroke={p.Stroke} />` + "\n",
		"views/num.crest":    `<f:icon name="x" size={n.Size} stroke={n.Stroke} />` + "\n",
		"go.mod":             appGoMod(t, root),
		"main.go": `package main

import (
	"context"
	"fmt"
	"strings"

	"example.com/app/views"
)

func show(r func(*strings.Builder) error) {
	var b strings.Builder
	err := r(&b)
	fmt.Printf("%s|%v\n", strings.TrimSpace(b.String()), err)
}

func main() {
	for _, p := range []views.Page{
		{Size: "16", Stroke: "1.75"},
		{},
		{Size: "16\" onload=\"alert(1)", Stroke: "2"},
		{Size: "16", Stroke: "2\" onclick=\"x"},
		{Size: "-3"},
		{Stroke: "NaN"},
	} {
		show(func(b *strings.Builder) error { return p.Render(context.Background(), b) })
	}
	show(func(b *strings.Builder) error { return views.Num{Size: 12, Stroke: 0.5}.Render(context.Background(), b) })
}
`,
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
	sum, err := os.ReadFile(filepath.Join(root, "go.sum"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "go.sum"), sum, 0o644); err != nil {
		t.Fatal(err)
	}
	c := compiler.New(
		compiler.WithPlugins(icon.Element(icon.WithDir(filepath.Join(dir, "assets", "icons")))),
		compiler.WithSink(plugin.DirSink(filepath.Join(dir, "out"), "/assets")),
		compiler.WithCache(plugin.FileCache(filepath.Join(dir, "cache"))),
	)
	diags, err := c.Generate(context.Background(), filepath.Join(dir, "views"))
	if err != nil || compiler.HasErrors(diags) {
		t.Fatalf("Generate: %v %+v", err, diags)
	}
	cmd := exec.Command("go", "run", ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	got, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go run: %v\n%s", err, got)
	}
	lines := strings.Split(strings.TrimSpace(string(got)), "\n")
	want := []string{
		`width="16" height="16" stroke-width="1.75" aria-hidden="true" focusable="false"><path d="M1 1"/></svg>|<nil>`,
		`stroke-width="2" width="20" height="20" aria-hidden="true" focusable="false"><path d="M1 1"/></svg>|<nil>`,
		`|iconset: size must be a positive integer`,
		`|iconset: stroke must be a positive number`,
		`|iconset: size must be a positive integer`,
		`|iconset: stroke must be a positive number`,
		`width="12" height="12" stroke-width="0.5" aria-hidden="true" focusable="false"><path d="M1 1"/></svg>|<nil>`,
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(want), got)
	}
	for i, w := range want {
		if !strings.HasSuffix(lines[i], w) {
			t.Errorf("line %d:\n got  %s\n want …%s", i, lines[i], w)
		}
	}
	if strings.Contains(string(got), "onload") || strings.Contains(string(got), "onclick") {
		t.Errorf("hostile string reached the markup:\n%s", got)
	}
}

// appGoMod requires the local fletch module and replaces every Fletch
// module of the checkout with its directory.
func appGoMod(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("module example.com/app\n\ngo 1.27\n\nrequire (\n\tgithub.com/fletchhq/fletch v0.0.0\n\tgithub.com/fletchhq/fletch/crest v0.0.0\n)\n\nreplace (\n")
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); p != root && (name == "testdata" || name == "examples" || name == "bench" || strings.HasPrefix(name, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != "go.mod" {
			return nil
		}
		src, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(src)) {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "module" && strings.HasPrefix(f[1], "github.com/fletchhq/fletch") {
				b.WriteString("\t" + f[1] + " => " + filepath.Dir(p) + "\n")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b.WriteString(")\n")
	return b.String()
}
