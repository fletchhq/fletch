// Package icon is the built-in <f:icon> Crest element. It uses only the
// public crest/ast and crest/plugin API.
//
//	<f:icon name="lucide:check" size="16" stroke="1.75" class="text-green-600" />
//	<f:icon name={n.Icon} size={s.ChevronSize()} class={cls} />
//
// name "set:icon" reads <dir>/set/icon.svg; a name without a set reads
// <dir>/icon.svg. When every attribute is constant the SVG is inlined at
// build time. A Go expression for size, class, or stroke renders the
// build-time SVG through iconset.Source; a Go expression for name looks
// the icon up at render time in the set installed with iconset.Use.
package icon

import (
	"context"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/elements/icon/iconset"
)

// DefaultDir is where icons are read from, relative to the directory the
// compiler runs in (the app root).
var DefaultDir = filepath.Join("assets", "icons")

const iconsetPkg = "github.com/fletchhq/fletch/elements/icon/iconset"

type element struct {
	dir string
}

// Option configures Element.
type Option func(*element)

// WithDir reads icons from dir instead of DefaultDir.
func WithDir(dir string) Option { return func(e *element) { e.dir = dir } }

// Element returns the <f:icon> plugin.
func Element(opts ...Option) plugin.ElementPlugin {
	e := &element{dir: DefaultDir}
	for _, o := range opts {
		o(e)
	}
	return e
}

func (e *element) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:         "f:icon",
		Description: "An SVG icon, inlined at build time when its attributes are constant.",
		Mode:        plugin.StaticOrRuntime,
		Version:     "1",
		Attrs: []plugin.AttrSpec{
			{Name: "name", Type: plugin.String, Required: true, Doc: `"set:icon" reads assets/icons/set/icon.svg; a Go expression is looked up in the iconset.Use set at render time`},
			{Name: "class", Type: plugin.String},
			{Name: "size", Type: plugin.Int, Default: "20", Doc: "width and height in pixels; a Go expression may be any integer, float, or string type and goes through iconset.Size"},
			{Name: "stroke", Type: "float64", Doc: "stroke-width of the icon, such as 1.75; unset keeps the SVG's own; a Go expression may be any integer, float, or string type and goes through iconset.Stroke"},
		},
	}
}

func (e *element) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	o := iconset.Options{Class: el.StaticAttr("class")}
	var dynamic []string
	for _, a := range el.Attrs {
		if a.Kind == ast.AttrExpr {
			dynamic = append(dynamic, a.Name)
		}
	}
	if !isDynamic(el, "size") {
		o.Size, _ = strconv.Atoi(el.StaticAttr("size"))
	}
	if el.Attr("stroke") != nil && !isDynamic(el, "stroke") {
		f, err := strconv.ParseFloat(el.StaticAttr("stroke"), 64)
		if err != nil || f <= 0 || math.IsInf(f, 0) {
			return plugin.Result{}, el.Errorf("stroke %q must be a positive number, such as 1.75", el.StaticAttr("stroke"))
		}
		o.Stroke = f
	}
	if isDynamic(el, "name") {
		return runtimeCall(el, o, sel("iconset", "Icon"), nil)
	}
	name := el.StaticAttr("name")
	set := iconset.New(os.DirFS(e.dir))
	out, err := set.Render(name, o)
	if err != nil {
		return plugin.Result{}, el.Errorf("icon %q: %v", name, err)
	}
	if len(dynamic) == 0 {
		return plugin.Result{HTML: out}, nil
	}
	src, err := set.SVG(name)
	if err != nil {
		return plugin.Result{}, el.Errorf("icon %q: %v", name, err)
	}
	return runtimeCall(el, o, sel("iconset", "Source"), &goast.BasicLit{Kind: token.STRING, Value: strconv.Quote(string(src))})
}

func isDynamic(el *ast.Element, name string) bool {
	a := el.Attr(name)
	return a != nil && a.Kind == ast.AttrExpr
}

// runtimeCall returns fn(first, iconset.Options{...}). first is the name
// expression when it is nil. Constant attributes are passed as the values
// o holds and Go expressions as written.
func runtimeCall(el *ast.Element, o iconset.Options, fn goast.Expr, first goast.Expr) (plugin.Result, error) {
	expr := func(name string) (goast.Expr, error) {
		a := el.Attr(name)
		x, err := parser.ParseExpr(a.Value)
		if err != nil {
			return nil, &ast.Error{Pos: a.ValuePos, Msg: fmt.Sprintf("%s: %v", name, err)}
		}
		return x, nil
	}
	if first == nil {
		x, err := expr("name")
		if err != nil {
			return plugin.Result{}, err
		}
		first = x
	}
	fields := []struct {
		attr, field string
		lit         goast.Expr
		convert     string
	}{
		{"size", "Size", &goast.BasicLit{Kind: token.INT, Value: strconv.Itoa(o.Size)}, "Size"},
		{"class", "Class", &goast.BasicLit{Kind: token.STRING, Value: strconv.Quote(o.Class)}, ""},
		{"stroke", "Stroke", &goast.BasicLit{Kind: token.FLOAT, Value: strconv.FormatFloat(o.Stroke, 'g', -1, 64)}, "Stroke"},
	}
	var elts []goast.Expr
	for _, f := range fields {
		v := f.lit
		if isDynamic(el, f.attr) {
			x, err := expr(f.attr)
			if err != nil {
				return plugin.Result{}, err
			}
			v = x
			if f.convert != "" {
				v = &goast.CallExpr{Fun: sel("iconset", f.convert), Args: []goast.Expr{x}}
			}
		} else if el.Attr(f.attr) == nil {
			continue
		}
		elts = append(elts, &goast.KeyValueExpr{Key: goast.NewIdent(f.field), Value: v})
	}
	return plugin.Result{Call: &plugin.RuntimeCall{
		Imports: []string{iconsetPkg},
		Expr: &goast.CallExpr{
			Fun:  fn,
			Args: []goast.Expr{first, &goast.CompositeLit{Type: sel("iconset", "Options"), Elts: elts}},
		},
	}}, nil
}

func sel(pkg, name string) *goast.SelectorExpr {
	return &goast.SelectorExpr{X: goast.NewIdent(pkg), Sel: goast.NewIdent(name)}
}
