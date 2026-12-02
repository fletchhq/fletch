package img_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
	"github.com/fletchhq/fletch/elements/img"
	"github.com/fletchhq/fletch/images"
)

var presets = []images.Preset{
	{Name: "hero", Widths: []int{400, 800, 1600}, Placeholder: images.Blur},
	{Name: "card", Widths: []int{200}, Aspect: images.Ratio(4, 3), Formats: []images.Format{images.PNG, images.JPEG}},
	{Name: "avatar", Widths: []int{48, 96}, Aspect: images.Ratio(1, 1)},
}

func photo(t *testing.T, w, h int) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			m.Set(x, y, color.RGBA{uint8(x), uint8(y), 99, 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

type countingProcessor struct {
	images.Processor
	n *atomic.Int32
}

func (c countingProcessor) Process(ctx context.Context, r io.Reader, op images.Op, w io.Writer) (images.Info, error) {
	c.n.Add(1)
	return c.Processor.Process(ctx, r, op, w)
}

type app struct {
	dir   string
	count atomic.Int32
}

func newApp(t *testing.T) *app {
	t.Helper()
	a := &app{dir: t.TempDir()}
	a.write(t, "assets/img/hero.png", photo(t, 800, 400))
	a.write(t, "views/page.go", []byte("package views\n\ntype Page struct {\n\tKey, Name, Preset string\n}\n"))
	return a
}

func (a *app) write(t *testing.T, name string, data []byte) {
	t.Helper()
	p := filepath.Join(a.dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (a *app) compile(t *testing.T, crest string) *compiler.Output {
	t.Helper()
	a.write(t, "views/page.crest", []byte(crest))
	c := compiler.New(
		compiler.WithPlugins(img.Element(
			img.Presets(presets...),
			img.WithDir(filepath.Join(a.dir, "assets")),
			img.WithProcessor(countingProcessor{images.NewProcessor(images.Limits{}), &a.count}),
		)),
		compiler.WithSink(plugin.DirSink(filepath.Join(a.dir, "out"), "/assets/gen")),
		compiler.WithCache(plugin.FileCache(filepath.Join(a.dir, "cache"))),
	)
	outs, err := c.CompileDir(context.Background(), filepath.Join(a.dir, "views"))
	if err != nil {
		t.Fatal(err)
	}
	return outs[0]
}

func codes(out *compiler.Output) []string {
	var c []string
	for _, d := range out.Diagnostics {
		c = append(c, d.Code+": "+d.Message)
	}
	return c
}

const page = `<main>
<f:img src="img/hero.png" preset="hero" sizes="100vw" alt="The team" priority />
<f:img src="img/hero.png" preset="card" alt="" class="c" />
<f:img src={images.Stored(p.Key)} preset="avatar" sizes="48px" alt={p.Name} />
</main>
`

// renderTest renders the compiled view with an images.Service in the
// context and writes the HTML to $OUT.
const renderTest = `package views

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/elements/img/rt"
	"github.com/fletchhq/fletch/images"
)

type uploads map[string]string

func (u uploads) Open(_ context.Context, key string) (io.ReadCloser, error) {
	b, err := os.ReadFile(u[key])
	if err != nil {
		return nil, images.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func TestRender(t *testing.T) {
	svc := images.New(
		images.WithPresets(images.Preset{Name: "avatar", Widths: []int{48, 96}, Aspect: images.Ratio(1, 1)}),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStored, images.StorageSource(uploads{"u/1.png": os.Getenv("AVATAR")})),
		images.WithAuthorizer(images.AuthorizerFunc(func(context.Context, images.Ref) error { return nil })),
	)
	ctx := rt.WithService(context.Background(), svc)
	ctx = crest.WithAssetResolver(ctx, crest.AssetResolverFunc(func(l string) string { return "/assets/" + l }))
	var out strings.Builder
	if err := (&Page{Key: "u/1.png", Name: "Ann <admin>"}).Render(ctx, &out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("OUT"), []byte(out.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
`

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// render builds the generated code in a module of its own, against this
// repository's modules, and returns the HTML it renders.
func (a *app) render(t *testing.T, code []byte) string {
	t.Helper()
	root := repoRoot(t)
	mods := map[string]string{
		"github.com/fletchhq/fletch":             ".",
		"github.com/fletchhq/fletch/assets":      "assets",
		"github.com/fletchhq/fletch/ax":          "ax",
		"github.com/fletchhq/fletch/crest":       "crest",
		"github.com/fletchhq/fletch/crest/tools": "crest/tools",
		"github.com/fletchhq/fletch/images":      "images",
		"github.com/fletchhq/fletch/live":        "live",
		"github.com/fletchhq/fletch/router":      "router",
	}
	var gomod strings.Builder
	gomod.WriteString("module example.com/app\n\ngo 1.27\n\nrequire (\n")
	for m := range mods {
		gomod.WriteString("\t" + m + " v0.0.0\n")
	}
	gomod.WriteString(")\n\nreplace (\n")
	for m, d := range mods {
		gomod.WriteString("\t" + m + " => " + filepath.Join(root, d) + "\n")
	}
	gomod.WriteString(")\n")
	a.write(t, "go.mod", []byte(gomod.String()))
	var sum []byte
	for _, d := range []string{".", "crest/tools"} {
		b, _ := os.ReadFile(filepath.Join(root, d, "go.sum"))
		sum = append(sum, b...)
	}
	a.write(t, "go.sum", sum)
	a.write(t, "views/page_crest.go", code)
	a.write(t, "views/render_test.go", []byte(renderTest))
	a.write(t, "avatar.png", photo(t, 300, 200))

	out := filepath.Join(a.dir, "out.html")
	cmd := exec.Command("go", "test", "-count=1", "./views")
	cmd.Dir = a.dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=-mod=mod", "OUT="+out, "AVATAR="+filepath.Join(a.dir, "avatar.png"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go test of the generated view: %v\n%s\n--- generated code:\n%s", err, b, code)
	}
	html, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(html)
}

func TestImgRendersStaticAndRuntime(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the generated code")
	}
	a := newApp(t)
	out := a.compile(t, page)
	if compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("diagnostics: %v", codes(out))
	}
	html := a.render(t, out.Code)

	tag := func(marker string) string {
		t.Helper()
		for _, m := range regexp.MustCompile(`<(img|source)\b[^>]*>`).FindAllString(html, -1) {
			if strings.Contains(m, marker) {
				return m
			}
		}
		t.Fatalf("no tag with %s in\n%s", marker, html)
		return ""
	}
	expect := func(tag string, attrs ...string) {
		t.Helper()
		for _, a := range attrs {
			if !regexp.MustCompile(a).MatchString(tag) {
				t.Errorf("%s lacks %s", tag, a)
			}
		}
	}
	const h8 = `\.[0-9a-f]{8}\.`
	hero := tag(`alt="The team"`)
	expect(hero, `src="/assets/gen/hero-800`+h8+`png"`,
		`srcset="/assets/gen/hero-400`+h8+`png 400w, /assets/gen/hero-800`+h8+`png 800w"`,
		`sizes="100vw"`, `width="800"`, `height="400"`, `fetchpriority="high"`, `decoding="async"`,
		`style="background:url\(data:image/jpeg;base64,[A-Za-z0-9+/=]+\) center/cover no-repeat"`)
	if strings.Contains(hero, "loading=") || strings.Contains(html, "hero-1600") {
		t.Errorf("priority image is lazy, or the original was upscaled: %s", hero)
	}
	expect(tag(`class="c"`), `src="/assets/gen/hero-200`+h8+`jpg"`, `srcset="/assets/gen/hero-200`+h8+`jpg 200w"`,
		`width="200"`, `height="150"`, `alt=""`, `loading="lazy"`)
	expect(tag(`<source`), `type="image/png"`, `srcset="/assets/gen/hero-200`+h8+`png 200w"`)
	if !strings.Contains(html, "<picture><source") || !strings.Contains(html, "></picture>") || strings.Count(html, "<picture>") != 1 {
		t.Errorf("want exactly one <picture>, for the two-format card preset:\n%s", html)
	}
	avatar := `<img src="/_fletch/img/p/avatar/96/png/stored/u%2F1.png" srcset="/_fletch/img/p/avatar/48/png/stored/u%2F1.png 48w, /_fletch/img/p/avatar/96/png/stored/u%2F1.png 96w" sizes="48px" width="96" height="96" alt="Ann &lt;admin&gt;" loading="lazy" decoding="async">`
	if !strings.Contains(html, avatar) {
		t.Errorf("runtime avatar missing:\nwant %s\nin   %s", avatar, html)
	}

	for name, size := range map[string][2]int{"hero-400.*.png": {400, 200}, "hero-800.*.png": {800, 400}, "hero-200.*.jpg": {200, 150}} {
		matches, _ := filepath.Glob(filepath.Join(a.dir, "out", name))
		if len(matches) != 1 {
			t.Fatalf("%s: emitted %v", name, matches)
		}
		f, _ := os.Open(matches[0])
		cfg, _, err := image.DecodeConfig(f)
		f.Close()
		if err != nil || cfg.Width != size[0] || cfg.Height != size[1] {
			t.Errorf("%s is %dx%d (%v), want %v", name, cfg.Width, cfg.Height, err, size)
		}
	}
}

func TestImgBuildCache(t *testing.T) {
	a := newApp(t)
	const src = `<f:img src="img/hero.png" preset="hero" alt="%s" />` + "\n"
	if out := a.compile(t, strings.Replace(src, "%s", "one", 1)); compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("%v", codes(out))
	}
	first := a.count.Load()
	if first != 2 {
		t.Fatalf("encoded %d variants, want 2 (800 and 1600 collapse to the 800px original)", first)
	}
	if out := a.compile(t, strings.Replace(src, "%s", "two", 1)); compiler.HasErrors(out.Diagnostics) {
		t.Fatalf("%v", codes(out))
	}
	if a.count.Load() != first {
		t.Fatalf("changing alt re-encoded images: %d encodes", a.count.Load())
	}
}

func TestImgDiagnostics(t *testing.T) {
	a := newApp(t)
	for _, tt := range []struct{ src, code, msg string }{
		{`<f:img src="img/hero.png" preset="banner" alt="" />`, "W0331", "must be one of hero, card, avatar"},
		{`<f:img src="img/hero.png" preset="hero" />`, "W0331", `missing required attribute "alt"`},
		{`<f:img src="img/missing.png" preset="hero" alt="" />`, "W0340", "img/missing.png"},
		{`<f:img src="../secret.png" preset="hero" alt="" />`, "W0340", "must be a path under"},
		{`<f:img src={images.Stored(p.Key)} preset={p.Preset} alt="" />`, "W0340", "preset must be a constant"},
	} {
		out := a.compile(t, tt.src+"\n")
		got := codes(out)
		if len(got) != 1 || !strings.HasPrefix(got[0], tt.code) || !strings.Contains(got[0], tt.msg) {
			t.Errorf("%s: diagnostics %v, want one %s with %q", tt.src, got, tt.code, tt.msg)
		}
	}
}

func TestImgSpec(t *testing.T) {
	spec := img.Element(img.Presets(presets...)).Spec()
	if spec.Tag != "f:img" || spec.Mode != plugin.StaticOrRuntime || spec.RawBody {
		t.Fatalf("spec = %+v", spec)
	}
	want := map[string]plugin.AttrSpec{
		"src":      {Name: "src", Type: "images.Ref", Required: true},
		"preset":   {Name: "preset", Type: plugin.Enum, Required: true, Enum: []string{"hero", "card", "avatar"}},
		"sizes":    {Name: "sizes", Type: plugin.String},
		"alt":      {Name: "alt", Type: plugin.String, Required: true},
		"priority": {Name: "priority", Type: plugin.Bool, Default: "false"},
		"class":    {Name: "class", Type: plugin.String},
	}
	if len(spec.Attrs) != len(want) {
		t.Fatalf("attrs = %+v", spec.Attrs)
	}
	for _, a := range spec.Attrs {
		w := want[a.Name]
		if a.Type != w.Type || a.Required != w.Required || a.Default != w.Default || strings.Join(a.Enum, ",") != strings.Join(w.Enum, ",") {
			t.Errorf("%s = %+v, want %+v", a.Name, a, w)
		}
	}
}
