package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

const catalogSchema = `package schema

import "github.com/fletchhq/fletch/nock/schema"

var Tables = []*schema.TableDef{
	schema.Table("catalog",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Timestamps(),
	),
	schema.Table("categories",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("name").Text().NotNull().Unique(),
	),
	schema.Table("products",
		schema.Col("id").BigInt().PrimaryKey(),
		schema.Col("name").Text().NotNull(),
		schema.Col("sku").VarChar(32).NotNull().Unique(),
		schema.Col("price_cents").BigInt().NotNull(),
		schema.Col("stock").Int().NotNull().Default("0"),
		schema.Col("active").Bool().NotNull().Default("true"),
		schema.Col("status").Text().NotNull().Check("status IN ('draft', 'active')"),
		schema.Col("category_id").BigInt().Null().References("categories.id"),
		schema.Col("notes").Text().Null(),
		schema.Col("released_on").Date().Null(),
		schema.Col("specs").JSONB().Null(),
		schema.Timestamps(),
	).Index("price_cents"),
}
`

// TestMakeResourceAndAdminPage scaffolds an app, declares two tables, and
// makes their admin resources and two admin pages: the output compiles,
// its generated tests pass, fletch check finds no W07xx problem beyond the
// W0705 note on the unindexed timestamps, and fletch ax inspect admin
// reports what was made.
func TestMakeResourceAndAdminPage(t *testing.T) {
	newScaffoldApp(t)
	t.Setenv("GOFLAGS", "-mod=mod")
	mustMake(t, "module", "catalog")
	if err := os.WriteFile("modules/catalog/schema/schema.go", []byte(catalogSchema), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "db", "generate", "catalog", "--non-interactive"); code != 0 {
		t.Fatalf("db generate: %d %s %s", code, out, errOut)
	}

	r := mustMake(t, "resource", "product")
	if !contains(r.Files, "modules/catalog/admin_product.go") || !contains(r.Files, "modules/catalog/admin_product_test.go") ||
		!contains(r.Files, "modules/catalog/admin.go") || !contains(r.Files, "bootstrap/admin.go") || !contains(r.Updated, "bootstrap/app.go") {
		t.Fatalf("make resource product = %+v", r)
	}
	if !strings.Contains(strings.Join(r.Hints, "\n"), "products.category_id references categories") {
		t.Errorf("no hint that category_id stays a plain field: %v", r.Hints)
	}
	mustMake(t, "resource", "category", "--table", "categories")
	if r := mustMake(t, "resource", "product", "--force"); len(r.Updated) != 0 && contains(r.Updated, "bootstrap/app.go") {
		t.Errorf("a forced remake edited bootstrap/app.go again: %+v", r)
	}
	mustMake(t, "admin-page", "restock", "--record", "products")
	mustMake(t, "admin-page", "sales_report", "--module", "catalog")

	for _, f := range []string{"modules/catalog/admin_product.go", "modules/catalog/admin.go", "bootstrap/admin.go"} {
		golden(t, f, "make_"+strings.ReplaceAll(filepath.Base(filepath.Dir(f))+"_"+filepath.Base(f), ".go", ".go.golden"))
	}
	src, _ := os.ReadFile("modules/catalog/admin_product.go")
	for _, want := range []string{
		`admin.Text("name", admin.Get(func(r *schema.ProductsRow) string { return r.Name })).Col(schema.Products.Name).Required().Searchable()`,
		`admin.Text("sku", admin.Get(func(r *schema.ProductsRow) string { return r.SKU })).MaxLen(32).Col(schema.Products.SKU).Required().Sortable().Searchable()`,
		`admin.Money("price_cents"`, `admin.Toggle("active"`, `admin.Status("status"`, `admin.Opt("draft", "Draft")`,
		`admin.BelongsTo("category_id", admin.GetNull(func(r *schema.ProductsRow) *int64 { return r.CategoryID }), categoriesResource).Col(schema.Products.CategoryID).Nullable()`,
		`admin.Date("released_on"`, `admin.JSON("specs"`, `.ExceptOnForms().Sortable()`, `admin.Version(schema.Products.UpdatedAt)`,
	} {
		if !strings.Contains(string(src), want) {
			t.Errorf("admin_product.go lacks %s", want)
		}
	}

	if out := goIn(t, ".", "build", "./..."); out != "" {
		t.Fatalf("go build: %s", out)
	}
	out := goIn(t, ".", "test", "-count=1", "-v", "./modules/catalog/...")
	for _, want := range []string{"--- PASS: TestProductAdminCRUD", "--- PASS: TestProductAdminDeniesAGuest", "--- PASS: TestCategoryAdminCRUD", "ok  \texample.com/demo/modules/catalog"} {
		if !strings.Contains(out, want) {
			t.Fatalf("generated tests: missing %q:\n%s", want, out)
		}
	}

	stdout, errOut, code := runCLI(t, "check", "--json")
	var diags []ax.Diagnostic
	if json.Unmarshal([]byte(stdout), &diags) != nil {
		t.Fatalf("check: %d %s %s", code, stdout, errOut)
	}
	for _, d := range diags {
		stamps := d.Code == "W0705" && (strings.Contains(d.Message, `"created_at"`) || strings.Contains(d.Message, `"updated_at"`))
		if strings.HasPrefix(d.Code, "W07") && !stamps || d.Severity == ax.SeverityError {
			t.Errorf("check after make resource: %+v", d)
		}
	}
	if code != 0 {
		t.Fatalf("check exit %d: %s %s", code, stdout, errOut)
	}

	stdout, errOut, code = axInspectCLI(t, "admin", "--json")
	var panels []ax.AdminPanelInspect
	if code != 0 || json.Unmarshal([]byte(stdout), &panels) != nil || len(panels) != 1 {
		t.Fatalf("ax inspect admin: %d %s\n%s", code, errOut, stdout)
	}
	p := panels[0]
	if p.Path != "/admin" || len(p.Resources) != 2 || len(p.Pages) != 1 || p.Pages[0].Path != "/admin/pages/sales-report" {
		t.Fatalf("panel = %+v", p)
	}
	for _, res := range p.Resources {
		if res.Slug == "products" && (len(res.Pages) != 1 || res.Pages[0].Can != "catalog:restock") {
			t.Errorf("products pages = %+v", res.Pages)
		}
	}
}

func TestMakeResourceRefusals(t *testing.T) {
	newScaffoldApp(t)
	for _, c := range []struct {
		args []string
		code string
	}{
		{[]string{"resource", "ghost"}, "no_table"},
		{[]string{"resource", "notes", "--module", "billing"}, "wrong_module"},
		{[]string{"admin-page", "board"}, "no_module"},
		{[]string{"resource", "notes", "--panel", "Bad Panel"}, "invalid_name"},
	} {
		out, _, code := runCLI(t, append([]string{"make"}, append(c.args, "--json")...)...)
		if code == 0 || !strings.Contains(out, `"code": "`+c.code+`"`) {
			t.Errorf("make %v: exit %d %s", c.args, code, out)
		}
	}
}

// golden compares file with testdata/admin/<name>, rewriting it with
// -update-admin.
func golden(t *testing.T, file, name string) {
	t.Helper()
	got, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(goldenDir(t), name)
	if *updateAdminGolden {
		if err := os.WriteFile(p, got, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("%s differs from %s (rerun with -update-admin):\n%s", file, p, got)
	}
}
