// Package alpine is the built-in <f:alpine /> Crest element. It uses only
// the public crest/ast and crest/plugin API.
//
//	<head>
//	  <f:alpine />                 <!-- the app's default build -->
//	  <f:alpine mode="standard" /> <!-- needs alpine.Standard() and 'unsafe-eval' -->
//	</head>
//
// It renders the script tags of the Alpine.js bundle the app serves with
// fletch.WithAlpine: the $fletch plugin, then Alpine, both deferred and
// carrying the request's CSP nonce. Put it in a layout, outside any Live
// root.
package alpine

import (
	"context"
	goast "go/ast"
	"go/token"
	"strconv"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

const runtimePkg = "github.com/fletchhq/fletch/elements/alpine/rt"

type element struct{}

// Element returns the <f:alpine> plugin.
func Element() plugin.ElementPlugin { return element{} }

func (element) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:         "f:alpine",
		Description: "Script tags that load Alpine.js and the $fletch Live bridge served by fletch.WithAlpine.",
		Mode:        plugin.StaticOnly,
		Version:     "1",
		Attrs: []plugin.AttrSpec{
			{Name: "mode", Type: plugin.Enum, Enum: []string{"csp", "standard"}, Doc: "the Alpine build; unset uses the app's default (csp unless alpine.Standard()); standard needs 'unsafe-eval' in script-src"},
		},
	}
}

func (element) Build(_ context.Context, _ *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	mode := el.StaticAttr("mode")
	return plugin.Result{Call: &plugin.RuntimeCall{
		Imports: []string{runtimePkg},
		Expr: &goast.CallExpr{
			Fun:  &goast.SelectorExpr{X: goast.NewIdent("alpinert"), Sel: goast.NewIdent("Tags")},
			Args: []goast.Expr{&goast.BasicLit{Kind: token.STRING, Value: strconv.Quote(mode)}},
		},
	}}, nil
}
