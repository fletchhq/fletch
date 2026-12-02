// Package csrf is the built-in <f:csrf /> Crest element. It uses only the
// public crest/ast and crest/plugin API.
//
//	<form method="post" action="/profile">
//	  <f:csrf />
//	  ...
//	</form>
//
// It renders <input type="hidden" name="_csrf" value="..."> with the token
// of the request, which the auth.CSRF middleware (fletch.CSRF) checks on
// every unsafe request. name="..." renames the field; it must match
// auth.WithCSRFField.
package csrf

import (
	"context"
	goast "go/ast"
	"go/token"
	"strconv"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

const runtimePkg = "github.com/fletchhq/fletch/elements/csrf/rt"

type element struct{}

// Element returns the <f:csrf> plugin.
func Element() plugin.ElementPlugin { return element{} }

func (element) Spec() plugin.ElementSpec {
	return plugin.ElementSpec{
		Tag:         "f:csrf",
		Description: "A hidden input carrying the request's CSRF token.",
		Mode:        plugin.StaticOnly,
		Version:     "1",
		Attrs: []plugin.AttrSpec{
			{Name: "name", Type: plugin.String, Default: "_csrf", Doc: "the form field; must match auth.WithCSRFField"},
		},
	}
}

func (element) Build(_ context.Context, _ *plugin.BuildContext, el *ast.Element) (plugin.Result, error) {
	name := el.StaticAttr("name")
	if name == "" {
		return plugin.Result{}, el.Errorf("name must not be empty")
	}
	return plugin.Result{Call: &plugin.RuntimeCall{
		Imports: []string{runtimePkg},
		Expr: &goast.CallExpr{
			Fun:  &goast.SelectorExpr{X: goast.NewIdent("csrfrt"), Sel: goast.NewIdent("Field")},
			Args: []goast.Expr{&goast.BasicLit{Kind: token.STRING, Value: strconv.Quote(name)}},
		},
	}}, nil
}
