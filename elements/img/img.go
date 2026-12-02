// Package img is the built-in <f:img> Crest element. It uses only the
// public crest/ast and crest/plugin API.
//
//	<f:img src="img/hero.jpg" preset="hero" sizes="100vw" alt="The team" priority />
//	<f:img src={images.Stored(u.AvatarKey)} preset="avatar" sizes="48px" alt={u.Name} />
//
// A literal src is a file under the assets directory: its variants,
// intrinsic size, and placeholder are built at compile time and emitted as
// content-addressed artifacts. Any dynamic attribute turns the element into
// a call to the runtime helper in elements/img/rt, which asks the request's
// images.Service.
package img

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/images"
)

const (
	runtimePkg = "github.com/fletchhq/fletch/elements/img/rt"
	imagesPkg  = "github.com/fletchhq/fletch/images"
	version    = "1"
)

type element struct {
	presets []images.Preset
	proc    images.Processor
	dir     string
}

// Option configures Element.
type Option func(*element)

// Presets sets the presets preset= may name. Use the same values the app
// gives images.WithPresets.
func Presets(ps ...images.Preset) Option {
	return func(e *element) { e.presets = append(e.presets, ps...) }
}

// WithProcessor builds static variants with p instead of the pure-Go
// processor. Use the processor the app's images.Service uses.
func WithProcessor(p images.Processor) Option { return func(e *element) { e.proc = p } }

// WithDir reads literal src paths from dir instead of "assets".
func WithDir(dir string) Option { return func(e *element) { e.dir = dir } }

// Element returns the <f:img> plugin.
func Element(opts ...Option) plugin.ElementPlugin {
	e := &element{dir: "assets"}
	for _, o := range opts {
		o(e)
	}
	if e.proc == nil {
		e.proc = images.NewProcessor(images.Limits{})
	}
	return e
}

func (e *element) Spec() plugin.ElementSpec {
	names := make([]string, len(e.presets))
	for i, p := range e.presets {
		names[i] = p.Name
	}
	return plugin.ElementSpec{
		Tag:         "f:img",
		Description: "A responsive image: srcset variants, intrinsic size, and a placeholder from an image preset.",
		Mode:        plugin.StaticOrRuntime,
		Version:     version,
		Attrs: []plugin.AttrSpec{
			{Name: "src", Type: "images.Ref", Required: true, Doc: `a path under assets/, such as "img/hero.jpg", or an images.Ref expression`},
			{Name: "preset", Type: plugin.Enum, Enum: names, Required: true},
			{Name: "sizes", Type: plugin.String, Doc: "the sizes attribute of the srcset"},
			{Name: "alt", Type: plugin.String, Required: true, Doc: `alt="" marks a decorative image`},
			{Name: "priority", Type: plugin.Bool, Default: "false", Doc: "load eagerly with fetchpriority=high"},
			{Name: "class", Type: plugin.String},
		},
	}
}

func (e *element) preset(name string) (images.Preset, bool) {
	for _, p := range e.presets {
		if p.Name == name {
			return p, true
		}
	}
	return images.Preset{}, false
}

func (e *element) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	if a := el.Attr("preset"); a != nil && a.Kind == ast.AttrExpr {
		return plugin.Result{}, el.Errorf("preset must be a constant: it bounds which sizes the server will make")
	}
	p, ok := e.preset(el.StaticAttr("preset"))
	if !ok {
		return plugin.Result{}, el.Errorf("unknown preset %q", el.StaticAttr("preset"))
	}
	for _, a := range el.Attrs {
		if a.Kind == ast.AttrExpr {
			return e.runtime(el)
		}
	}
	return e.static(ctx, bc, el, p)
}

// static builds every variant of the preset at compile time and returns
// markup whose URLs resolve through asset() at render time, so a CDN
// change needs no rebuild.
func (e *element) static(ctx context.Context, bc *plugin.BuildContext, el *ast.Element, p images.Preset) (plugin.Result, error) {
	key := el.StaticAttr("src")
	if !fs.ValidPath(key) || key == "." {
		return plugin.Result{}, el.Errorf("src %q must be a path under %s/, such as img/hero.jpg", key, e.dir)
	}
	data, err := os.ReadFile(filepath.Join(e.dir, filepath.FromSlash(key)))
	if err != nil {
		return plugin.Result{}, el.Errorf("src %q: %v", key, err)
	}
	info, err := e.proc.Probe(ctx, bytes.NewReader(data))
	if err != nil {
		return plugin.Result{}, el.Errorf("src %q: %v", key, err)
	}
	sum := sha256.Sum256(data)
	srcHash := hex.EncodeToString(sum[:])
	base := artifactBase(key)

	var refs []plugin.AssetRef
	built := map[images.Variant]string{}
	vs := images.PresetVariants(p, info, e.proc.Formats())
	for _, v := range vs {
		out, err := bc.Cache.Do(ctx, e.cacheKey(srcHash, fmt.Sprintf("%+v", v.Op)), func(ctx context.Context) ([]byte, error) {
			var b bytes.Buffer
			_, err := e.proc.Process(ctx, bytes.NewReader(data), v.Op, &b)
			return b.Bytes(), err
		})
		if err != nil {
			return plugin.Result{}, el.Errorf("src %q at %dpx: %v", key, v.Width, err)
		}
		ref, err := bc.Sink.Emit(ctx, base+"-"+strconv.Itoa(v.Width), formatExt(v.Op.Format), out)
		if err != nil {
			return plugin.Result{}, err
		}
		refs = append(refs, ref)
		built[v] = ref.Logical
	}

	var placeholder string
	if p.Placeholder == images.Blur {
		out, err := bc.Cache.Do(ctx, e.cacheKey(srcHash, "placeholder"), func(ctx context.Context) ([]byte, error) {
			uri, err := e.proc.Placeholder(ctx, bytes.NewReader(data), images.PlaceholderSpec{Kind: images.Blur})
			return []byte(uri), err
		})
		if err != nil {
			return plugin.Result{}, el.Errorf("src %q placeholder: %v", key, err)
		}
		placeholder = string(out)
	}

	pic := picture(vs, built)
	return plugin.Result{Assets: refs, Crest: []ast.Node{markup(pic, el, placeholder)}}, nil
}

// cacheKey depends on the image bytes and the transform only, so editing
// alt text or sizes does not re-encode anything.
func (e *element) cacheKey(srcHash, op string) plugin.Key {
	sum := sha256.Sum256([]byte("f:img\x00" + version + "\x00" + e.proc.Name() + "\x00" + srcHash + "\x00" + op))
	return plugin.Key(hex.EncodeToString(sum[:]))
}

func artifactBase(key string) string {
	name := strings.TrimSuffix(path.Base(key), path.Ext(key))
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	if b.Len() == 0 || b.String()[0] == '-' || b.String()[0] == '_' {
		return "img" + b.String()
	}
	return b.String()
}

func formatExt(f images.Format) string {
	if f == images.JPEG {
		return "jpg"
	}
	return string(f)
}

type staticSource struct {
	typ    string
	srcset string
}

type staticPicture struct {
	sources       []staticSource
	typ, src      string
	srcset        string
	width, height int
}

// picture groups variants by format, best first; the last format is the
// <img> fallback. Srcsets are Go expressions over asset().
func picture(vs []images.Variant, built map[images.Variant]string) staticPicture {
	var pic staticPicture
	var formats []images.Format
	parts := map[images.Format][]string{}
	last := map[images.Format]string{}
	for _, v := range vs {
		f := v.Op.Format
		if _, ok := parts[f]; !ok {
			formats = append(formats, f)
		}
		parts[f] = append(parts[f], ast.AssetCall(built[v])+" + "+strconv.Quote(" "+strconv.Itoa(v.Width)+"w"))
		last[f] = built[v]
		if v.Width*v.Height > pic.width*pic.height {
			pic.width, pic.height = v.Width, v.Height
		}
	}
	join := func(f images.Format) string { return strings.Join(parts[f], ` + ", " + `) }
	for i, f := range formats {
		if i == len(formats)-1 {
			pic.typ, pic.srcset, pic.src = f.MediaType(), join(f), ast.AssetCall(last[f])
			break
		}
		pic.sources = append(pic.sources, staticSource{typ: f.MediaType(), srcset: join(f)})
	}
	return pic
}

func markup(pic staticPicture, el *ast.Element, placeholder string) ast.Node {
	sizes := el.StaticAttr("sizes")
	parts := []ast.Node{ast.ExprAttr("src", pic.src), ast.ExprAttr("srcset", pic.srcset)}
	if sizes != "" {
		parts = append(parts, ast.Attr("sizes", sizes))
	}
	parts = append(parts,
		ast.Attr("width", strconv.Itoa(pic.width)),
		ast.Attr("height", strconv.Itoa(pic.height)),
		ast.Attr("alt", el.StaticAttr("alt")),
	)
	if class := el.StaticAttr("class"); class != "" {
		parts = append(parts, ast.Attr("class", class))
	}
	if el.StaticAttr("priority") == "true" {
		parts = append(parts, ast.Attr("fetchpriority", "high"))
	} else {
		parts = append(parts, ast.Attr("loading", "lazy"))
	}
	parts = append(parts, ast.Attr("decoding", "async"))
	if placeholder != "" {
		parts = append(parts, ast.Attr("style", "background:url("+placeholder+") center/cover no-repeat"))
	}
	img := ast.Elem("img", parts...)
	if len(pic.sources) == 0 {
		return img
	}
	var children []ast.Node
	for _, s := range pic.sources {
		sp := []ast.Node{ast.Attr("type", s.typ), ast.ExprAttr("srcset", s.srcset)}
		if sizes != "" {
			sp = append(sp, ast.Attr("sizes", sizes))
		}
		children = append(children, ast.Elem("source", sp...))
	}
	return ast.Elem("picture", append(children, img)...)
}

// runtime returns a call into the rt package. Static attributes are passed
// as literals and dynamic ones as the template's own expressions.
func (e *element) runtime(el *ast.Element) (plugin.Result, error) {
	imports := []string{runtimePkg}
	usesImages := false
	expr := func(name string, lit func(string) goast.Expr) (goast.Expr, error) {
		a := el.Attr(name)
		if a == nil {
			return lit(""), nil
		}
		if a.Kind != ast.AttrExpr {
			return lit(el.StaticAttr(name)), nil
		}
		x, err := parser.ParseExpr(a.Value)
		if err != nil {
			return nil, &ast.Error{Pos: a.ValuePos, Msg: fmt.Sprintf("%s: %v", name, err)}
		}
		goast.Inspect(x, func(n goast.Node) bool {
			if sel, ok := n.(*goast.SelectorExpr); ok {
				if id, ok := sel.X.(*goast.Ident); ok && id.Name == "images" {
					usesImages = true
				}
			}
			return true
		})
		return x, nil
	}
	str := func(s string) goast.Expr { return &goast.BasicLit{Kind: token.STRING, Value: strconv.Quote(s)} }
	boolean := func(s string) goast.Expr { return goast.NewIdent(strconv.FormatBool(s == "true")) }
	staticRef := func(s string) goast.Expr {
		usesImages = true
		return &goast.CallExpr{Fun: sel("images", "Static"), Args: []goast.Expr{str(s)}}
	}

	var fields []goast.Expr
	var args [2]goast.Expr
	var err error
	if args[0], err = expr("src", staticRef); err != nil {
		return plugin.Result{}, err
	}
	if args[1], err = expr("alt", str); err != nil {
		return plugin.Result{}, err
	}
	for _, f := range []struct {
		attr, field string
		lit         func(string) goast.Expr
	}{
		{"preset", "Preset", str},
		{"sizes", "Sizes", str},
		{"class", "Class", str},
		{"priority", "Priority", boolean},
	} {
		v, err := expr(f.attr, f.lit)
		if err != nil {
			return plugin.Result{}, err
		}
		fields = append(fields, &goast.KeyValueExpr{Key: goast.NewIdent(f.field), Value: v})
	}
	if usesImages {
		imports = append(imports, imagesPkg)
	}
	return plugin.Result{Call: &plugin.RuntimeCall{
		Imports: imports,
		Expr: &goast.CallExpr{
			Fun:  sel("rt", "Picture"),
			Args: []goast.Expr{args[0], &goast.CompositeLit{Type: sel("rt", "Options"), Elts: fields}, args[1]},
		},
	}}, nil
}

func sel(pkg, name string) *goast.SelectorExpr {
	return &goast.SelectorExpr{X: goast.NewIdent(pkg), Sel: goast.NewIdent(name)}
}
