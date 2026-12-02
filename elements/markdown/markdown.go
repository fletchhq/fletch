// Package markdown is the built-in <f:markdown> Crest element. Its body is
// captured raw, rendered to HTML once at build time, and cached; it uses
// only the public crest/ast and crest/plugin API.
//
//	<f:markdown>
//	  # Release notes
//	  Braces like {this} and tags like <b> are text, not template syntax.
//	</f:markdown>
//
// The renderer covers the CommonMark core: ATX and setext headings,
// paragraphs, emphasis, code spans, fenced and indented code, links and
// images, lists, blockquotes, and thematic breaks. Raw HTML is escaped and
// link and image URLs are limited to http, https, mailto, tel, and
// relative URLs.
package markdown

import (
	"context"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

type element struct{}

// Element returns the <f:markdown> plugin.
func Element() plugin.ElementPlugin { return element{} }

func (element) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:         "f:markdown",
		Description: "Renders its Markdown body to HTML at build time. Raw HTML in the body is escaped.",
		RawBody:     true,
		Mode:        plugin.StaticOnly,
		Version:     "1",
	}
}

func (e element) Build(ctx context.Context, bc *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	out, err := bc.Cache.Do(ctx, plugin.KeyOf(e.Spec(), el), func(context.Context) ([]byte, error) {
		return []byte(render(plugin.Dedent(el.RawBody))), nil
	})
	if err != nil {
		return plugin.Result{}, el.Errorf("markdown: %v", err)
	}
	if len(out) == 0 {
		return plugin.Result{Crest: []ast.Node{}}, nil
	}
	return plugin.Result{HTML: string(out)}, nil
}
