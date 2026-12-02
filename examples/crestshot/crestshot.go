// Package crestshot is GoShot's <CodeShot> Crest element: a third-party
// compiler plugin built only on the public crest/plugin and crest/ast API.
//
//	<CodeShot lang="go" alt="Hello world">
//	func main() {
//		fmt.Println("hello, {fletch}")
//	}
//	</CodeShot>
//
// The body is captured raw, rendered to a PNG once at build time with
// github.com/watzon/goshot, cached, and emitted as a content-addressed
// artifact.
package crestshot

import (
	"bytes"
	"cmp"
	"context"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/watzon/goshot"
	"github.com/watzon/goshot/chrome"
	"github.com/watzon/goshot/code"
)

const goshotPath = "github.com/watzon/goshot"

type element struct {
	theme  string
	preset string
}

// Option configures Element.
type Option func(*element)

// Theme sets the default Chroma theme for snippets without a theme attribute.
func Theme(name string) Option { return func(e *element) { e.theme = name } }

// Preset renders through <f:img> with this image preset when the compiler
// also has <f:img>, as under Fletch. The <f:img> assets directory must
// contain the sink's gen/ directory so it can read the emitted PNG.
func Preset(name string) Option { return func(e *element) { e.preset = name } }

// Element returns the <CodeShot> plugin.
func Element(opts ...Option) plugin.ElementPlugin {
	e := &element{theme: "dracula"}
	for _, o := range opts {
		o(e)
	}
	return e
}

func (e *element) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:         "CodeShot",
		Description: "Renders a code snippet to a syntax-highlighted PNG at build time with GoShot.",
		RawBody:     true,
		Mode:        plugin.StaticOnly,
		Version:     "1",
		Attrs: []plugin.AttrSpec{
			{Name: "lang", Type: plugin.String, Required: true, Doc: "Chroma lexer name, such as go or html"},
			{Name: "theme", Type: plugin.String, Default: e.theme, Doc: "Chroma theme name"},
			{Name: "format", Type: plugin.Enum, Enum: []string{"png"}, Default: "png"},
			{Name: "alt", Type: plugin.String, Doc: "defaults to the first line of the snippet"},
		},
	}
}

func (e *element) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	lang := el.StaticAttr("lang")
	theme := cmp.Or(el.StaticAttr("theme"), e.theme)
	format := cmp.Or(el.StaticAttr("format"), "png")
	if format != "png" {
		return plugin.Result{}, el.Errorf("CodeShot: format %q is not supported; GoShot renders png", format)
	}
	if !slices.Contains(code.Themes(), theme) {
		return plugin.Result{}, el.Errorf("CodeShot: unknown theme %q", theme)
	}
	body := plugin.Dedent(el.RawBody)
	if strings.TrimSpace(body) == "" {
		return plugin.Result{}, el.Errorf("CodeShot: the snippet is empty")
	}

	key := plugin.KeyOf(e.Spec(), el, []byte(theme), []byte(goshotVersion()))
	shot, err := bc.Cache.Do(ctx, key, func(context.Context) ([]byte, error) {
		return render(lang, theme, body)
	})
	if err != nil {
		return plugin.Result{}, el.Errorf("CodeShot: %v", err)
	}
	w, h, err := plugin.ImageSize(format, shot)
	if err != nil {
		return plugin.Result{}, el.Errorf("CodeShot: %v", err)
	}
	ref, err := bc.Sink.Emit(ctx, "codeshot", format, shot)
	if err != nil {
		return plugin.Result{}, err
	}
	alt := el.StaticAttr("alt")
	if alt == "" {
		alt = strings.TrimSpace(strings.SplitN(body, "\n", 2)[0])
	}

	assets := []plugin.AssetRef{ref}
	if e.preset != "" && bc.Has("f:img") {
		return plugin.Result{Assets: assets, Crest: []ast.Node{ast.Elem("f:img",
			ast.Attr("src", ref.Logical), ast.Attr("preset", e.preset), ast.Attr("alt", alt))}}, nil
	}
	return plugin.Result{Assets: assets, Crest: []ast.Node{ast.Elem("img",
		ast.ExprAttr("src", ast.AssetCall(ref.Logical)),
		ast.Attr("width", strconv.Itoa(w)), ast.Attr("height", strconv.Itoa(h)),
		ast.Attr("alt", alt), ast.Attr("loading", "lazy"), ast.Attr("decoding", "async"))}}, nil
}

func render(lang, theme, body string) ([]byte, error) {
	img, err := goshot.New().
		WithContent(code.New(body).WithLanguage(lang).WithTheme(theme)).
		WithChrome(chrome.Mac().WithTitleBarMatchingContent()).
		Image()
	if err != nil {
		return nil, err
	}
	var b bytes.Buffer
	if err := goshot.Encode(&b, img, "png"); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// goshotVersion keys the cache on the GoShot release, so an upgrade that
// changes rendering cannot serve stale images.
func goshotVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, d := range info.Deps {
		if d.Path == goshotPath {
			if d.Replace != nil {
				return d.Replace.Path + "@" + d.Replace.Version
			}
			return d.Version
		}
	}
	return ""
}
