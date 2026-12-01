package compiler

import (
	"bytes"
	"context"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"image"
	"image/png"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

// codeShot is a test double of GoShot's <CodeShot>: a static-only RawBody
// element that renders its snippet to a PNG at build time.
type codeShot struct{ builds *atomic.Int32 }

func (c codeShot) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:         "CodeShot",
		Description: "Renders a code snippet to an image at build time.",
		RawBody:     true,
		Mode:        plugin.StaticOnly,
		Version:     "1",
		Attrs: []plugin.AttrSpec{
			{Name: "lang", Type: plugin.String, Required: true},
			{Name: "theme", Type: plugin.String, Default: "dracula"},
			{Name: "format", Type: plugin.Enum, Enum: []string{"png", "svg"}, Default: "png"},
			{Name: "alt", Type: plugin.String},
		},
	}
}

func (c codeShot) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	format := el.StaticAttr("format")
	body := plugin.Dedent(el.RawBody)
	shot, err := bc.Cache.Do(ctx, plugin.KeyOf(c.Spec(), el), func(context.Context) ([]byte, error) {
		c.builds.Add(1)
		lines := strings.Count(body, "\n") + 1
		img := image.NewRGBA(image.Rect(0, 0, 8*len(strings.Split(body, "\n")[0]), 16*lines))
		for i := range img.Pix {
			img.Pix[i] = body[i%len(body)]
		}
		var b bytes.Buffer
		err := png.Encode(&b, img)
		return b.Bytes(), err
	})
	if err != nil {
		return plugin.Result{}, el.Errorf("CodeShot: %v", err)
	}
	w, h, err := plugin.ImageSize(format, shot)
	if err != nil {
		return plugin.Result{}, err
	}
	ref, err := bc.Sink.Emit(ctx, "codeshot", format, shot)
	if err != nil {
		return plugin.Result{}, err
	}
	alt := el.StaticAttr("alt")
	if alt == "" {
		alt = strings.Split(body, "\n")[0]
	}
	return plugin.Result{Assets: []plugin.AssetRef{ref}, Crest: []ast.Node{ast.Elem("img",
		ast.ExprAttr("src", ast.AssetCall(ref.Logical)),
		ast.Attr("width", strconv.Itoa(w)), ast.Attr("height", strconv.Itoa(h)),
		ast.Attr("alt", alt), ast.Attr("loading", "lazy"))}}, nil
}

// avatar is a StaticOrRuntime element: a static src bakes to HTML, a
// dynamic src becomes a call into a runtime helper package.
type avatar struct{}

const avatarRuntime = "example.com/app/avatarrt"

func (avatar) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:     "Avatar",
		Mode:    plugin.StaticOrRuntime,
		Version: "1",
		Attrs: []plugin.AttrSpec{
			{Name: "src", Type: plugin.URL, Required: true},
			{Name: "size", Type: plugin.Int, Default: "48"},
		},
	}
}

func (avatar) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	size := el.StaticAttr("size")
	src := el.Attr("src")
	if src.Kind != ast.AttrExpr {
		return plugin.Result{HTML: fmt.Sprintf(`<img class="avatar" src="%s" width="%s" height="%s">`, src.Value, size, size)}, nil
	}
	e, err := parser.ParseExpr(src.Value)
	if err != nil {
		return plugin.Result{}, err
	}
	return plugin.Result{Call: &plugin.RuntimeCall{
		Imports: []string{avatarRuntime},
		Expr: &goast.CallExpr{
			Fun:  &goast.SelectorExpr{X: goast.NewIdent("avatarrt"), Sel: goast.NewIdent("Img")},
			Args: []goast.Expr{goast.NewIdent("ctx"), e, &goast.BasicLit{Kind: token.INT, Value: size}},
		},
	}}, nil
}

func TestPackageConstsAreStaticAttributes(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/page.go": `package views

const IconSize = 16

const (
	Lang  = "g" + "o"
	Theme = "dracula"
	Big   = IconSize * 4
	_     = iota
	Small
)

type Page struct{ Theme string }
`,
		"views/page.crest": "<div><CodeShot lang={Lang} theme={Theme}>x</CodeShot><Avatar src=\"/a.png\" size={IconSize} /><Avatar src=\"/b.png\" size={Big} /><Avatar src=\"/c.png\" size={Small} /></div>\n",
	})
	var builds atomic.Int32
	outs, err := newTestCompiler(t, &builds, filepath.Join(mod, "cache")).CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(outs[0].Diagnostics) {
		t.Fatalf("%v %+v", err, outs[0].Diagnostics)
	}
	code := string(outs[0].Code)
	for _, want := range []string{
		`<img class=\"avatar\" src=\"/a.png\" width=\"16\" height=\"16\">`,
		`<img class=\"avatar\" src=\"/b.png\" width=\"64\" height=\"64\">`,
		`<img class=\"avatar\" src=\"/c.png\" width=\"4\" height=\"4\">`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
	if builds.Load() != 1 || strings.Contains(code, "avatarrt") {
		t.Fatalf("consts must bake statically: builds = %d\n%s", builds.Load(), code)
	}
}

// iconStub is a static-only element shaped like <f:icon>.
type iconStub struct{}

func (iconStub) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:     "f:icon",
		Mode:    plugin.StaticOnly,
		Version: "1",
		Attrs: []plugin.AttrSpec{
			{Name: "name", Type: plugin.String, Required: true},
			{Name: "size", Type: plugin.Int, Default: "24"},
		},
	}
}

func (iconStub) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	return plugin.Result{HTML: fmt.Sprintf(`<svg data-icon="%s" width="%s"></svg>`, el.StaticAttr("name"), el.StaticAttr("size"))}, nil
}

func TestLoopVariableShadowsPackageConst(t *testing.T) {
	const pageGo = `package views

const IconSize = 16

type Page struct{ Sizes []int }
`
	compile := func(t *testing.T, crest string) *Output {
		t.Helper()
		mod := writeModule(t, map[string]string{"views/page.go": pageGo, "views/page.crest": crest})
		outs, err := New(WithPlugins(iconStub{})).CompileDir(context.Background(), filepath.Join(mod, "views"))
		if err != nil {
			t.Fatal(err)
		}
		return outs[0]
	}

	out := compile(t, `<div><f:icon name="lucide:check" size={IconSize} /></div>`+"\n")
	if HasErrors(out.Diagnostics) || !strings.Contains(string(out.Code), `width=\"16\"`) {
		t.Fatalf("unshadowed const must bake statically: %+v\n%s", out.Diagnostics, out.Code)
	}

	for _, src := range []string{
		`{for _, IconSize := range p.Sizes key IconSize}<f:icon name="lucide:check" size={IconSize} />{/for}`,
		`{for _, IconSize := range p.Sizes key IconSize}<span>{if true}<f:icon name="lucide:check" size={IconSize * 2} />{/if}</span>{/for}`,
		`{for IconSize := range p.Sizes key IconSize}<f:icon name="lucide:check" size={IconSize} />{/for}`,
	} {
		out := compile(t, src+"\n")
		var codes []string
		for _, d := range out.Diagnostics {
			codes = append(codes, d.Code)
		}
		if !slices.Contains(codes, "W0332") || strings.Contains(string(out.Code), `width=\"16\"`) {
			t.Errorf("%s: shadowed const must be rejected with W0332, got %v\n%s", src, codes, out.Code)
		}
	}
}
