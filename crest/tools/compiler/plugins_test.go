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
	"strconv"
	"strings"
	"sync/atomic"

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
