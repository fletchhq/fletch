package crestshot_test

import (
	"bytes"
	"context"
	"image"
	_ "image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
	"github.com/fletchhq/fletch/crest/tools/compilerhost"
	"github.com/fletchhq/fletch/examples/crestshot"
)

const snippet = `<CodeShot lang="go">
    func main() {
    	fmt.Println("hi {name}") // <b>not a tag</b>
    }
  </CodeShot>
`

type build struct {
	outs   []*compiler.Output
	assets string
}

func views(t *testing.T, crest string) string {
	t.Helper()
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "page.go"), []byte("package views\n\ntype Page struct{}\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "page.crest"), []byte(crest), 0o644)
	return dir
}

func compileWith(t *testing.T, dir string, cache plugin.BuildCache, ps ...plugin.ElementPlugin) build {
	t.Helper()
	assets := t.TempDir()
	if cache == nil {
		cache = plugin.FileCache(t.TempDir())
	}
	c := compiler.New(
		compiler.WithPlugins(ps...),
		compiler.WithSink(plugin.DirSink(assets, "/assets")),
		compiler.WithCache(cache),
	)
	outs, err := c.CompileDir(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return build{outs: outs, assets: assets}
}

func ok(t *testing.T, b build) *compiler.Output {
	t.Helper()
	if len(b.outs) != 1 {
		t.Fatalf("got %d outputs", len(b.outs))
	}
	o := b.outs[0]
	if compiler.HasErrors(o.Diagnostics) {
		t.Fatalf("diagnostics: %+v", o.Diagnostics)
	}
	return o
}

func TestSpec(t *testing.T) {
	s := crestshot.Element(crestshot.Theme("monokai")).Spec()
	if s.Tag != "CodeShot" || !s.RawBody || s.Mode != plugin.StaticOnly || s.Version != "1" {
		t.Fatalf("spec = %+v", s)
	}
	attrs := map[string]plugin.AttrSpec{}
	for _, a := range s.Attrs {
		attrs[a.Name] = a
	}
	if !attrs["lang"].Required {
		t.Error("lang must be required")
	}
	if attrs["theme"].Default != "monokai" {
		t.Errorf("theme default = %q", attrs["theme"].Default)
	}
	if f := attrs["format"]; f.Type != plugin.Enum || !slices.Equal(f.Enum, []string{"png"}) || f.Default != "png" {
		t.Errorf("format = %+v", f)
	}
	if _, ok := attrs["alt"]; !ok {
		t.Error("missing alt")
	}
}

func TestRendersImg(t *testing.T) {
	b := compileWith(t, views(t, snippet), nil, crestshot.Element())
	o := ok(t, b)
	if len(o.Assets) != 1 || !strings.HasPrefix(o.Assets[0].Logical, "gen/codeshot.") || !strings.HasSuffix(o.Assets[0].Logical, ".png") {
		t.Fatalf("assets = %+v", o.Assets)
	}
	data, err := os.ReadFile(filepath.Join(b.assets, strings.TrimPrefix(o.Assets[0].Logical, "gen/")))
	if err != nil {
		t.Fatal(err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" {
		t.Fatalf("decode: %v %q", err, format)
	}
	code := string(o.Code)
	for _, want := range []string{
		`width=\"` + strconv.Itoa(cfg.Width) + `\" height=\"` + strconv.Itoa(cfg.Height) + `\"`,
		`alt=\"func main() {\"`,
		`loading=\"lazy\"`,
		`crest.AssetURL(ctx, "` + o.Assets[0].Logical + `")`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("generated code missing %s\n%s", want, code)
		}
	}
	if strings.Contains(code, "not a tag") || strings.Contains(code, "p.name") {
		t.Errorf("raw body leaked into the template:\n%s", code)
	}
}

func TestExplicitAlt(t *testing.T) {
	src := strings.Replace(snippet, `lang="go"`, `lang="go" alt="Greeting"`, 1)
	o := ok(t, compileWith(t, views(t, src), nil, crestshot.Element()))
	if !strings.Contains(string(o.Code), `alt=\"Greeting\"`) {
		t.Fatalf("alt not used:\n%s", o.Code)
	}
}

func TestThemeChangesImage(t *testing.T) {
	a := ok(t, compileWith(t, views(t, snippet), nil, crestshot.Element()))
	b := ok(t, compileWith(t, views(t, snippet), nil, crestshot.Element(crestshot.Theme("github"))))
	c := ok(t, compileWith(t, views(t, strings.Replace(snippet, `lang="go"`, `lang="go" theme="github"`, 1)), nil, crestshot.Element()))
	if a.Assets[0].Hash == b.Assets[0].Hash {
		t.Error("Theme option did not change the image")
	}
	if b.Assets[0].Hash != c.Assets[0].Hash {
		t.Error("theme attribute and Theme option disagree")
	}
}

type countingCache struct {
	plugin.BuildCache
	runs atomic.Int32
}

func (c *countingCache) Do(ctx context.Context, key plugin.Key, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	return c.BuildCache.Do(ctx, key, func(ctx context.Context) ([]byte, error) {
		c.runs.Add(1)
		return fn(ctx)
	})
}

func TestCachedAcrossBuilds(t *testing.T) {
	dir := views(t, snippet)
	cache := &countingCache{BuildCache: plugin.FileCache(t.TempDir())}
	first := ok(t, compileWith(t, dir, cache, crestshot.Element()))
	second := ok(t, compileWith(t, dir, cache, crestshot.Element()))
	if n := cache.runs.Load(); n != 1 {
		t.Fatalf("rendered %d times, want 1", n)
	}
	if !bytes.Equal(first.Code, second.Code) {
		t.Fatal("cached build changed the generated code")
	}
}

type fakeImg struct{ got *ast.Element }

func (f *fakeImg) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{Tag: "f:img", Mode: plugin.StaticOnly, Version: "1", Attrs: []plugin.AttrSpec{
		{Name: "src", Type: plugin.String}, {Name: "preset", Type: plugin.String}, {Name: "alt", Type: plugin.String},
	}}
}

func (f *fakeImg) Build(_ context.Context, _ *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	f.got = el
	return plugin.Result{HTML: `<picture data-src="` + el.StaticAttr("src") + `"></picture>`}, nil
}

func TestPresetUsesFImg(t *testing.T) {
	img := &fakeImg{}
	o := ok(t, compileWith(t, views(t, snippet), nil, crestshot.Element(crestshot.Preset("code")), img))
	if img.got == nil {
		t.Fatal("<f:img> was not built")
	}
	if src := img.got.StaticAttr("src"); src != o.Assets[0].Logical {
		t.Errorf("src = %q, want %q", src, o.Assets[0].Logical)
	}
	if img.got.StaticAttr("preset") != "code" || img.got.StaticAttr("alt") != "func main() {" {
		t.Errorf("attrs = preset %q alt %q", img.got.StaticAttr("preset"), img.got.StaticAttr("alt"))
	}
}

func TestPresetWithoutFImgFallsBack(t *testing.T) {
	o := ok(t, compileWith(t, views(t, snippet), nil, crestshot.Element(crestshot.Preset("code"))))
	if !strings.Contains(string(o.Code), "<img width=") {
		t.Fatalf("want plain <img>:\n%s", o.Code)
	}
}

func TestErrors(t *testing.T) {
	for name, tc := range map[string]struct{ src, code, msg string }{
		"missing lang":  {`<CodeShot>x</CodeShot>`, "W0331", `missing required attribute "lang"`},
		"svg":           {`<CodeShot lang="go" format="svg">x</CodeShot>`, "W0331", "must be one of png"},
		"unknown theme": {`<CodeShot lang="go" theme="nope">x</CodeShot>`, "W0340", `unknown theme "nope"`},
		"unknown lang":  {`<CodeShot lang="klingon">x</CodeShot>`, "W0340", `no lexer for language "klingon"`},
		"empty":         {"<CodeShot lang=\"go\">\n  \n</CodeShot>", "W0340", "snippet is empty"},
		"dynamic":       {`<CodeShot lang={l}>x</CodeShot>`, "W0332", ""},
	} {
		t.Run(name, func(t *testing.T) {
			b := compileWith(t, views(t, tc.src), nil, crestshot.Element())
			var found bool
			for _, d := range b.outs[0].Diagnostics {
				if d.Code == tc.code && strings.Contains(d.Message, tc.msg) {
					found = true
				}
			}
			if !found {
				t.Fatalf("want %s %q, got %+v", tc.code, tc.msg, b.outs[0].Diagnostics)
			}
		})
	}
}

func assetBytes(t *testing.T, b build) map[string][]byte {
	t.Helper()
	m := map[string][]byte{}
	for _, ref := range b.outs[0].Assets {
		data, err := os.ReadFile(filepath.Join(b.assets, strings.TrimPrefix(ref.Logical, "gen/")))
		if err != nil {
			t.Fatal(err)
		}
		m[ref.Logical] = data
	}
	return m
}

func TestColdBuildsAreByteIdentical(t *testing.T) {
	dir := views(t, snippet+strings.Replace(snippet, `lang="go"`, `lang="go" theme="monokai"`, 1))
	first := compileWith(t, dir, nil, crestshot.Element())
	second := compileWith(t, dir, nil, crestshot.Element())
	a, b := ok(t, first), ok(t, second)
	if !bytes.Equal(a.Code, b.Code) {
		t.Fatalf("generated Go differs between cold builds:\n%s\n---\n%s", a.Code, b.Code)
	}
	if len(a.Assets) != 2 {
		t.Fatalf("want 2 assets, got %+v", a.Assets)
	}
	fa, fb := assetBytes(t, first), assetBytes(t, second)
	for name, data := range fa {
		if !bytes.Equal(data, fb[name]) {
			t.Errorf("%s differs between cold builds", name)
		}
	}
}

func TestExampleColdPluginsCheck(t *testing.T) {
	var stdout, stderr bytes.Buffer
	cache := t.TempDir()
	code := compilerhost.Run(context.Background(),
		[]string{"check", "--json", "--cold-plugins", "--assets", "example/assets", "--cache", cache, "./example"},
		&stdout, &stderr, compilerhost.Elements(crestshot.Element()))
	if code != 0 || strings.TrimSpace(stdout.String()) != "[]" {
		t.Fatalf("exit %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
}

func TestExampleGeneratedIsCurrent(t *testing.T) {
	b := compileWith(t, "example", nil, crestshot.Element())
	o := ok(t, b)
	committed, err := os.ReadFile(filepath.Join("example", "page_crest.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, o.Code) {
		t.Fatal("example/page_crest.go is stale; regenerate it (see example/main.go)")
	}
	for name, data := range assetBytes(t, b) {
		disk, err := os.ReadFile(filepath.Join("example", "assets", strings.TrimPrefix(name, "gen/")))
		if err != nil || !bytes.Equal(disk, data) {
			t.Fatalf("example asset %s missing or stale: %v", name, err)
		}
	}
}

func goCmd(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func TestStandaloneGuard(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the go command")
	}
	if m := regexp.MustCompile(`(?m)^github\.com/fletchhq/fletch( |$)`).FindString(goCmd(t, "list", "-m", "all")); m != "" {
		t.Fatalf("module graph contains the root fletch module: %q", m)
	}
	allowed := []string{"github.com/fletchhq/fletch/crest/ast", "github.com/fletchhq/fletch/crest/plugin", "github.com/fletchhq/fletch/examples/crestshot"}
	for _, imp := range strings.Fields(goCmd(t, "list", "-f", `{{join .Imports "\n"}}`, ".")) {
		if strings.HasPrefix(imp, "github.com/fletchhq/") && !slices.Contains(allowed, imp) {
			t.Errorf("plugin package imports %s", imp)
		}
	}
	for _, dep := range strings.Fields(goCmd(t, "list", "-deps", "-f", "{{.ImportPath}}", ".")) {
		if strings.HasPrefix(dep, "github.com/fletchhq/") && !slices.Contains(allowed, dep) {
			t.Errorf("plugin package depends on %s", dep)
		}
	}
}
