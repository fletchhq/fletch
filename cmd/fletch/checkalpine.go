package main

import (
	"bytes"
	goast "go/ast"
	"os"
	"regexp"
	"strconv"

	"github.com/fletchhq/fletch/ax"
)

const codeAlpineStandard = "W0315"

var standardAlpineRE = regexp.MustCompile(`<f:alpine\b[^>]*\bmode\s*=\s*["']standard["']`)

// checkAlpineStandard reports W0315, a warning, for each use of the
// standard Alpine build (alpine.Standard() or <f:alpine mode="standard">)
// in an app whose Go source never mentions 'unsafe-eval': the standard
// build evaluates directives with eval, so it only runs under a CSP that
// allows it, and allowing it should be a choice the app makes in code.
func checkAlpineStandard(t *sourceTree) []ax.Diagnostic {
	var uses []ax.Diagnostic
	aware := false
	for i, f := range t.files {
		if src, err := os.ReadFile(t.paths[i]); err == nil && bytes.Contains(src, []byte("'unsafe-eval'")) {
			aware = true
		}
		name := ""
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == "github.com/fletchhq/fletch/alpine" {
				name = "alpine"
				if imp.Name != nil {
					name = imp.Name.Name
				}
			}
		}
		if name == "" {
			continue
		}
		goast.Inspect(f, func(n goast.Node) bool {
			call, ok := n.(*goast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*goast.SelectorExpr)
			if !ok || sel.Sel.Name != "Standard" {
				return true
			}
			if x, ok := sel.X.(*goast.Ident); ok && x.Name == name {
				file, line, col := t.pos(call.Pos())
				uses = append(uses, alpineStandardDiag(file, line, col))
			}
			return true
		})
	}
	for _, p := range t.crest {
		src, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, m := range standardAlpineRE.FindAllIndex(src, -1) {
			line, col := lineCol(src, m[0])
			uses = append(uses, alpineStandardDiag(p, line, col))
		}
	}
	if aware {
		return nil
	}
	return uses
}

func alpineStandardDiag(file string, line, col int) ax.Diagnostic {
	return diag(codeAlpineStandard, ax.SeverityWarning, file, line, col,
		"the standard Alpine build evaluates directives with eval, so it runs only under a Content-Security-Policy whose script-src allows 'unsafe-eval'",
		"prefer the default @alpinejs/csp build with Alpine.data(...) components; to keep the standard build, add 'unsafe-eval' to script-src in your secure.Config on purpose")
}
