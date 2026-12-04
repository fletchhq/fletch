package main

import (
	"testing"

	"github.com/fletchhq/fletch/ax"
)

const alpineBootstrap = `package bootstrap

import (
	"github.com/fletchhq/fletch"
	al "github.com/fletchhq/fletch/alpine"
)

var opts = []fletch.Option{fletch.WithAlpine(al.Standard())}
`

func alpineDiags(t *testing.T, files map[string]string) []ax.Diagnostic {
	t.Helper()
	t.Chdir(t.TempDir())
	writeFiles(t, files)
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	return checkAlpineStandard(tree)
}

func TestCheckAlpineStandardWarns(t *testing.T) {
	diags := alpineDiags(t, map[string]string{
		"bootstrap/app.go":       alpineBootstrap,
		"ui/layouts/app.crest":   "<head><f:alpine mode=\"standard\" /></head>\n",
		"ui/layouts/other.crest": "<head><f:alpine /><f:alpine mode=\"csp\" /></head>\n",
	})
	if len(diags) != 2 {
		t.Fatalf("diags = %+v", diags)
	}
	for _, d := range diags {
		if d.Code != codeAlpineStandard || d.Severity != ax.SeverityWarning || d.Hint == "" {
			t.Errorf("diagnostic = %+v", d)
		}
	}
	if d := diags[0]; d.File != "bootstrap/app.go" || d.Line != 8 {
		t.Errorf("Go position = %+v", d)
	}
	if d := diags[1]; d.File != "ui/layouts/app.crest" || d.Line != 1 || d.Col != 7 {
		t.Errorf("Crest position = %+v", d)
	}
}

func TestCheckAlpineStandardQuietWhenUnsafeEvalIsChosen(t *testing.T) {
	diags := alpineDiags(t, map[string]string{
		"bootstrap/app.go":    alpineBootstrap,
		"bootstrap/secure.go": "package bootstrap\n\nvar scriptSrc = []string{\"'self'\", \"'unsafe-eval'\"}\n",
	})
	if len(diags) != 0 {
		t.Fatalf("diags = %+v", diags)
	}
	if diags := alpineDiags(t, map[string]string{
		"bootstrap/app.go": "package bootstrap\n\nimport \"github.com/fletchhq/fletch/alpine\"\n\nvar b = alpine.New()\n\ntype x struct{}\n\nfunc (x) Standard() {}\n\nvar _ = x{}.Standard\n",
	}); len(diags) != 0 {
		t.Fatalf("CSP default flagged: %+v", diags)
	}
}
