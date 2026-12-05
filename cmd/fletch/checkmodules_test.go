package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func tableSchema(pkg, table string) string {
	return "package " + pkg + "\n\nimport \"github.com/fletchhq/fletch/nock/schema\"\n\nvar Tables = []*schema.TableDef{\n\tschema.Table(\"" + table + "\", schema.Col(\"id\").BigInt().PrimaryKey()),\n}\n"
}

func checkDiags(t *testing.T) []ax.Diagnostic {
	t.Helper()
	out, errOut, code := runCLI(t, "check", "--json", "--go=false")
	var diags []ax.Diagnostic
	if err := json.Unmarshal([]byte(out), &diags); err != nil {
		t.Fatalf("check: exit %d %v\n%s\n%s", code, err, out, errOut)
	}
	return diags
}

func codes(diags []ax.Diagnostic, code string) []ax.Diagnostic {
	var out []ax.Diagnostic
	for _, d := range diags {
		if d.Code == code {
			out = append(out, d)
		}
	}
	return out
}

func TestCheckModuleBoundariesOwnershipAndMounting(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"go.mod":                       "module example.com/app\n\ngo 1.27\n",
		"bootstrap/app.go":             "package bootstrap\n\nimport (\n\t\"example.com/app/modules/alpha\"\n\t\"example.com/app/modules/beta\"\n)\n\nfunc mount(app interface{ Mount(...any) error }) error {\n\tb := beta.New()\n\treturn app.Mount(alpha.NewService(), b)\n}\n",
		"modules/alpha/module.go":      "package alpha\n\ntype Service struct{}\n\nfunc NewService() *Service { return &Service{} }\n",
		"modules/alpha/schema.go":      tableSchema("alpha", "alphas"),
		"modules/alpha/store.go":       "package alpha\n\ntype Store struct{}\n\nfunc OpenStore() Store { return Store{} }\n",
		"modules/alpha/views/index.go": "package views\n\ntype Index struct{}\n",
		"modules/beta/module.go":       "package beta\n\nimport (\n\t\"example.com/app/modules/alpha\"\n\talphaviews \"example.com/app/modules/alpha/views\"\n)\n\nvar _ = alpha.NewService\nvar _ alpha.Store\nvar _ = alpha.OpenStore\nvar _ alphaviews.Index\n",
		"modules/beta/schema.go":       tableSchema("beta", "betas"),
		"modules/beta/queries.sql":     "SELECT id FROM betas;\nSELECT a.id FROM betas b JOIN alphas a ON a.id = b.id;\n",
		"modules/beta/raw.go":          "package beta\n\nconst q = `SELECT * FROM \"alphas\" WHERE id = 1`\nconst own = \"SELECT * FROM betas\"\n",
		"modules/gamma/module.go":      "package gamma\n",
		"modules/notamodule/x.go":      "package notamodule\n",
	})
	diags := checkDiags(t)

	var boundary []string
	for _, d := range codes(diags, codeModuleBoundary) {
		boundary = append(boundary, d.File+": "+d.Message)
	}
	joined := strings.Join(boundary, "\n")
	for _, want := range []string{
		"modules/beta/module.go: module \"beta\" imports example.com/app/modules/alpha/views",
		"modules/beta/module.go: module \"beta\" uses alpha.Store",
		"modules/beta/module.go: module \"beta\" uses alpha.OpenStore",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing boundary diagnostic %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "alpha.NewService") || strings.Contains(joined, "alpha.Service") {
		t.Errorf("the public Service was flagged:\n%s", joined)
	}
	if len(boundary) != 3 {
		t.Errorf("boundary diagnostics = %d:\n%s", len(boundary), joined)
	}
	for _, d := range codes(diags, codeModuleBoundary) {
		if d.Severity != ax.SeverityError || d.Hint == "" || d.Line == 0 {
			t.Errorf("boundary diagnostic lacks severity, hint, or line: %+v", d)
		}
	}

	var owned []string
	for _, d := range codes(diags, codeTableOwnership) {
		owned = append(owned, d.File)
	}
	if strings.Join(owned, ",") != "modules/beta/queries.sql,modules/beta/raw.go" {
		t.Errorf("table ownership diagnostics in %v; want queries.sql and raw.go (betas is beta's own)", owned)
	}

	un := codes(diags, codeUnmounted)
	if len(un) != 1 || un[0].File != "modules/gamma/module.go" || un[0].Severity != ax.SeverityWarning || !strings.Contains(un[0].Message, `"gamma"`) {
		t.Errorf("unmounted = %+v", un)
	}
	if drift := codes(diags, codeSchemaDrift); len(drift) != 1 || !strings.Contains(drift[0].Message, "create_table") ||
		!strings.Contains(drift[0].Hint, "fletch db generate <name>") || !strings.Contains(drift[0].Hint, "fletch gen") {
		t.Errorf("schema drift = %+v", drift)
	}

	if _, _, code := runCLI(t, "db", "generate", "init", "--non-interactive"); code != 0 {
		t.Fatal("db generate")
	}
	if drift := codes(checkDiags(t), codeSchemaDrift); len(drift) != 0 {
		t.Errorf("drift after db generate: %+v", drift)
	}
	writeFiles(t, map[string]string{"modules/beta/schema.go": strings.Replace(tableSchema("beta", "betas"), `PrimaryKey()`, `PrimaryKey(), schema.Col("label").Text()`, 1)})
	if drift := codes(checkDiags(t), codeSchemaDrift); len(drift) != 1 || !strings.Contains(drift[0].Message, "add_column betas.label") {
		t.Errorf("drift after editing schema.go: %+v", drift)
	}
}

func TestCheckCardFieldsWithNames(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{"pay.crest": `<form>
  <input name="card_number" type="text">
  <input type="text" id="cardNumber" autocomplete="cc-number">
  <input name="holder" autocomplete="cc-number">
  <input name="cvv">
  <input name="cvc" type="password">
  <input name="exp_month">
  <input name="cardNumber">
  <input id="cc-number" name="x">
  <input name="order_number">
  <input name="email" autocomplete="email">
  <select name="expYear"></select>
  <input name={f.CardNumber}>
</form>
`})
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	diags := checkCardFields(tree)
	var lines []int
	for _, d := range diags {
		if d.Code != codeCardField || d.Severity != ax.SeverityWarning || d.File != "pay.crest" || d.Hint == "" {
			t.Errorf("diagnostic = %+v", d)
		}
		lines = append(lines, d.Line)
	}
	want := []int{2, 4, 5, 6, 7, 8, 9, 12, 13}
	if len(lines) != len(want) {
		t.Fatalf("flagged lines %v, want %v:\n%+v", lines, want, diags)
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("flagged lines %v, want %v", lines, want)
		}
	}
	if !strings.Contains(diags[0].Message, `"card_number"`) {
		t.Errorf("message = %q", diags[0].Message)
	}
}

func TestCheckFlagsCardFieldsInTemplatesEndToEnd(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"go.mod":          "module example.com/app\n\ngo 1.27\n",
		"pages/pay.go":    "package pages\n\ntype Pay struct{}\n",
		"pages/pay.crest": "<form>\n  <input name=\"cardNumber\">\n  <input name=\"email\">\n</form>\n",
	})
	if _, _, code := runCLI(t, "gen"); code != 0 {
		t.Skip("template compilation unavailable here")
	}
	out, _, code := runCLI(t, "check", "--json", "--go=false")
	if code != 0 || !strings.Contains(out, codeCardField) || !strings.Contains(out, "pages/pay.crest") {
		t.Fatalf("check: exit %d\n%s", code, out)
	}
}

func TestCheckImportedButUnmountedModule(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"bootstrap/app.go": `package bootstrap

import (
	"example.com/app/modules/home"
	"example.com/app/modules/listings"
	"example.com/app/modules/search"
)

var _ = listings.New

func mount(app interface{ Mount(...any) error }, db any) error {
	mods := []any{home.New(db)}
	mods = append(mods, search.New(db))
	return app.Mount(mods...)
}
`,
		"modules/home/module.go":     "package home\n\nfunc New(db any) any { return nil }\n",
		"modules/listings/module.go": "package listings\n\nfunc New(db any) any { return nil }\n",
		"modules/search/module.go":   "package search\n\nfunc New(db any) any { return nil }\n",
	})
	un := codes(checkDiags(t), codeUnmounted)
	if len(un) != 1 || un[0].File != "modules/listings/module.go" {
		t.Errorf("unmounted = %+v", un)
	}
	out, errOut, code := runCLI(t, "ax", "inspect", "modules", "--json")
	if code != 0 {
		t.Fatalf("ax inspect modules: exit %d %s", code, errOut)
	}
	var mods []moduleReport
	if err := json.Unmarshal([]byte(out), &mods); err != nil {
		t.Fatal(err)
	}
	mounted := map[string]bool{}
	for _, m := range mods {
		mounted[m.Name] = m.Mounted
	}
	if len(mods) != 3 || !mounted["home"] || mounted["listings"] || !mounted["search"] {
		t.Errorf("mounted = %v", mounted)
	}
}

func TestCheckMountedThroughConstructorWithError(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"bootstrap/app.go": `package bootstrap

import "example.com/app/modules/assistant"

func mount(app interface{ Mount(...any) error }, db any) error {
	asst, err := assistant.New(db)
	if err != nil {
		return err
	}
	return app.Mount(asst)
}
`,
		"modules/assistant/module.go": "package assistant\n\nfunc New(db any) (any, error) { return nil, nil }\n",
	})
	if un := codes(checkDiags(t), codeUnmounted); len(un) != 0 {
		t.Errorf("unmounted = %+v", un)
	}
}
