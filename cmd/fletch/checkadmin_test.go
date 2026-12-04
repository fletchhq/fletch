package main

import (
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
)

var updateAdminGolden = flag.Bool("update-admin", false, "rewrite testdata/admin golden files")

// adminAppMain is an app with one admin panel. The check fixtures swap one
// marked fragment each to break one W07xx rule.
const adminAppMain = `package main

import (
	"context"
	"log"
	"os"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/quiver"
)

type item struct {
	ID         int64  ` + "`db:\"id\"`" + `
	Name       string ` + "`db:\"name\"`" + `
	PriceCents int64  ` + "`db:\"price_cents\"`" + `
	PriceText  string ` + "`db:\"price_text\"`" + `
	Notes      string ` + "`db:\"notes\"`" + `
	CategoryID int64  ` + "`db:\"category_id\"`" + `
}

type category struct {
	ID   int64  ` + "`db:\"id\"`" + `
	Name string ` + "`db:\"name\"`" + `
}

type reindex struct{}

func (reindex) Kind() string { return "items.reindex" }

type stockPage struct{}

func (*stockPage) Mount(*live.Ctx) error                       { return nil }
func (*stockPage) RenderSlots(*slot.Track) slot.Rendered       { return slot.Rendered{} }

var (
	items      = nock.T("items")
	itemID     = nock.NewCol[int64]("items", "id")
	itemName   = nock.NewCol[string]("items", "name")
	itemPrice  = nock.NewCol[int64]("items", "price_cents")
	itemPriceT = nock.NewCol[string]("items", "price_text")
	itemNotes  = nock.NewCol[string]("items", "notes")
	itemCat    = nock.NewCol[int64]("items", "category_id")
	itemNick   = nock.NewCol[string]("items", "nickname")
	cats       = nock.T("categories")
	catID      = nock.NewCol[int64]("categories", "id")
	catName    = nock.NewCol[string]("categories", "name")
)

var _ = itemPriceT
var _ = itemNick

func main() {
	db, err := sqlite.Open("file::memory:")
	if err != nil {
		log.Fatal(err)
	}
	app := fletch.New(fletch.WithNock(db))
	quiver.Handle(app.Quiver(), func(context.Context, *quiver.Job[reindex]) error { return nil })
	pol, err := rbac.NewPolicy(rbac.Role{Name: "owner", Permissions: []rbac.Permission{"*"}})
	if err != nil {
		log.Fatal(err)
	}
	p := admin.New("admin", admin.WithPolicy(pol), admin.WithSubject(func(context.Context, string) (rbac.Subject, error) {
		return rbac.Subject{Roles: []string{"owner"}}, nil
	}) /*TXAUDIT*/, admin.WithTxAudit(admin.SQLAudit))
	categories := admin.NewResource("categories", admin.NockRepo[category](cats, catID, admin.Unscoped()), admin.Kind("category")).
		Key(func(c *category) int64 { return c.ID }).
		Title(func(c *category) string { return c.Name }).
		Fields(admin.Text("name", admin.Get(func(c *category) string { return c.Name })).Col(catName))
	res := admin.NewResource("items", admin.NockRepo[item](items, itemID /*SCOPE*/, admin.Unscoped()), admin.Kind("item") /*REQUIRETX*/).
		Key(func(i *item) int64 { return i.ID }) /*TITLE*/.Title(func(i *item) string { return i.Name }).
		Fields(
			admin.Text("name", admin.Get(func(i *item) string { return i.Name })).Col(itemName /*NAMECOL*/).Required().Sortable().Searchable(),
			admin.Money("price_cents", admin.Get(func(i *item) int64 { return i.PriceCents }), "USD").Col(itemPrice),
			admin.Text("price_text", admin.Get(func(i *item) string { return i.PriceText })).Col(itemPriceT) /*MONEY*/,
			admin.Text("notes", admin.Get(func(i *item) string { return i.Notes })).Col(itemNotes).Sensitive() /*SENSITIVE*/.Can("item:see-notes"),
			admin.Number("category_id", admin.Get(func(i *item) int64 { return i.CategoryID })).Col(itemCat) /*SORT*/,
			admin.BelongsTo("category", admin.Get(func(i *item) int64 { return i.CategoryID }), categories),
		).
		Actions(admin.Action[item, int64, struct{}]("reindex", "Reindex").Bulk().JobKind("items.reindex" /*JOB*/).
			Queue(func(context.Context, []int64, struct{}, admin.RunInfo) (quiver.JobArgs, error) { return reindex{}, nil }))
	res.Pages(admin.RecordPage[item, int64]("stock", "Stock", func() live.Component { return &stockPage{} } /*PAGECAN*/, admin.Can("item:stock")))
	if err := p.Register(res /*REGISTER*/, categories); err != nil {
		log.Fatal(err)
	}
	if err := fletch.MountAdmin(app, p); err != nil {
		log.Fatal(err)
	}
	if app.HandleInspectFlag(os.Args[1:], os.Stdout) {
		return
	}
}
`

// adminSnapshot is the schema snapshot of the fixture: items.name is
// indexed, items.category_id is not, and items has no nickname column.
func adminSnapshot(t *testing.T) string {
	t.Helper()
	b, err := diff.MarshalSnapshot(&diff.Schema{Tables: []schema.TableSpec{
		{Name: "categories", Columns: []schema.ColumnSpec{
			{Name: "id", Type: schema.Type{Kind: schema.KindBigInt}, PrimaryKey: true},
			{Name: "name", Type: schema.Type{Kind: schema.KindText}, NotNull: true},
		}},
		{Name: "items", Columns: []schema.ColumnSpec{
			{Name: "id", Type: schema.Type{Kind: schema.KindBigInt}, PrimaryKey: true},
			{Name: "name", Type: schema.Type{Kind: schema.KindText}, NotNull: true},
			{Name: "price_cents", Type: schema.Type{Kind: schema.KindBigInt}, NotNull: true},
			{Name: "price_text", Type: schema.Type{Kind: schema.KindText}, NotNull: true},
			{Name: "notes", Type: schema.Type{Kind: schema.KindText}, NotNull: true},
			{Name: "category_id", Type: schema.Type{Kind: schema.KindBigInt}, NotNull: true},
		}, Indexes: []schema.IndexSpec{{Name: "items_name_idx", Columns: []string{"name"}}}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func adminFixture(t *testing.T, swaps ...string) {
	t.Helper()
	src := adminAppMain
	for i := 0; i+1 < len(swaps); i += 2 {
		if !strings.Contains(src, swaps[i]) {
			t.Fatalf("fixture has no %q", swaps[i])
		}
		src = strings.Replace(src, swaps[i], swaps[i+1], 1)
	}
	dir := fletchApp(t, map[string]string{"main.go": src, "database/migrations/snapshot.json": adminSnapshot(t)})
	gomod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	gomod = append(gomod, "\nrequire github.com/fletchhq/fletch/admin v0.0.0\n"...)
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), gomod, 0o644); err != nil {
		t.Fatal(err)
	}
}

func adminDiagnostics(t *testing.T) []ax.Diagnostic {
	t.Helper()
	diags, err := runCheck(t.Context(), io.Discard, checkOptions{noGo: true})
	if err != nil {
		t.Fatal(err)
	}
	var out []ax.Diagnostic
	for _, d := range diags {
		if strings.HasPrefix(d.Code, "W07") {
			out = append(out, d)
		}
	}
	return out
}

func TestCheckAdminDiagnostics(t *testing.T) {
	for _, c := range []struct {
		code, sev string
		swaps     []string
		line      string
		msg       string
	}{
		{"W0700", "error", []string{"itemName /*NAMECOL*/", "itemNick"}, `admin.Text("name"`, "items.nickname"},
		{"W0701", "warning", []string{`admin.Text("price_text", admin.Get(func(i *item) string { return i.PriceText })).Col(itemPriceT) /*MONEY*/`,
			`admin.Money("price_text", admin.Get(func(i *item) int64 { return i.PriceCents }), "USD").ColJSON(nock.NewCol[[]byte]("items", "price_text"))`}, `admin.Money("price_text"`, "not an integer"},
		{"W0702", "error", []string{`"items.reindex" /*JOB*/`, `"items.rebuild"`}, `admin.Action[item, int64, struct{}]("reindex"`, `no quiver.Handle handles "items.rebuild"`},
		{"W0703", "error", []string{"res /*REGISTER*/, categories", "res"}, `admin.BelongsTo("category"`, `points at "categories", which is not registered`},
		{"W0704", "warning", []string{`.Sensitive() /*SENSITIVE*/.Can("item:see-notes")`, `.Sensitive()`}, `admin.Text("notes"`, `Sensitive field "notes"`},
		{"W0705", "info", []string{`.Col(itemCat) /*SORT*/`, `.Col(itemCat).Sortable()`}, `admin.Number("category_id"`, "has no index"},
		{"W0706", "error", []string{`/*TITLE*/.Title(func(i *item) string { return i.Name })`, ``}, `admin.NewResource("items"`, `has no Title`},
		{"W0707", "error", []string{`/*TXAUDIT*/, admin.WithTxAudit(admin.SQLAudit)`, ``, `/*REQUIRETX*/`, `, admin.RequireTxAudit()`}, `admin.NewResource("items"`, "has no WithTxAudit"},
		{"W0708", "warning", []string{`/*SCOPE*/, admin.Unscoped()`, ``}, `admin.NewResource("items"`, "its NockRepo has no Scope"},
		{"W0709", "warning", []string{`/*PAGECAN*/, admin.Can("item:stock")`, ``}, `admin.RecordPage[item, int64]("stock"`, `record page "stock"`},
	} {
		t.Run(c.code, func(t *testing.T) {
			adminFixture(t, c.swaps...)
			diags := adminDiagnostics(t)
			if len(diags) != 1 {
				t.Fatalf("want one %s, got %+v", c.code, diags)
			}
			d := diags[0]
			if d.Code != c.code || string(d.Severity) != c.sev || !strings.Contains(d.Message, c.msg) || d.Hint == "" || d.File != "main.go" {
				t.Fatalf("diagnostic = %+v", d)
			}
			src, _ := os.ReadFile("main.go")
			lines := strings.Split(string(src), "\n")
			if d.Line < 1 || d.Line > len(lines) || !strings.Contains(lines[d.Line-1], c.line) {
				t.Fatalf("%s points at line %d, want the line with %q", c.code, d.Line, c.line)
			}
		})
	}
}

func TestCheckAdminCleanAppHasNoDiagnostics(t *testing.T) {
	adminFixture(t)
	if diags := adminDiagnostics(t); len(diags) != 0 {
		t.Fatalf("a clean panel got %+v", diags)
	}
}

func TestRequiresAdmin(t *testing.T) {
	for _, c := range []struct {
		gomod string
		want  bool
	}{
		{"module x\n\nrequire github.com/fletchhq/fletch/admin v0.1.0\n", true},
		{"module x\n\nrequire (\n\tgithub.com/fletchhq/fletch v0.1.0\n\tgithub.com/fletchhq/fletch/admin v0.1.0 // indirect\n)\n", true},
		{"module x\n\nrequire github.com/fletchhq/fletch v0.1.0\n", false},
		{"module x\n\nreplace github.com/fletchhq/fletch/admin => ../admin\n", false},
		{"module x\n\nrequire github.com/fletchhq/fletch/adminx v0.1.0\n", false},
		{"module x\n\nrequire github.com/fletchhq/fletch v0.1.0\n\nreplace (\n\tgithub.com/fletchhq/fletch/admin => /src/admin\n)\n", false},
	} {
		if got := requiresAdmin([]byte(c.gomod)); got != c.want {
			t.Errorf("requiresAdmin(%q) = %v", c.gomod, got)
		}
	}
}

func TestAxInspectAdminGolden(t *testing.T) {
	adminFixture(t)
	out, errOut, code := axInspectCLI(t, "admin", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, errOut, out)
	}
	var panels []ax.AdminPanelInspect
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&panels); err != nil {
		t.Fatalf("not ax.AdminPanelInspect JSON: %v\n%s", err, out)
	}
	golden := filepath.Join(goldenDir(t), "inspect_admin.json")
	if *updateAdminGolden {
		if err := os.WriteFile(golden, []byte(out), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if out != string(want) {
		t.Fatalf("fletch ax inspect admin --json differs from %s (rerun with -update-admin):\n%s", golden, out)
	}
	text, _, code := axInspectCLI(t, "admin")
	if code != 0 || json.Valid([]byte(text)) || !strings.Contains(text, "resource items") || !strings.Contains(text, "reindex(queued)") {
		t.Fatalf("text output:\n%s", text)
	}
	if all, _, _ := axInspectCLI(t, "--json"); !strings.Contains(all, `"admin": [`) {
		t.Fatal("the overview has no admin section")
	}
}

func TestAxInspectAdminWithoutAnApp(t *testing.T) {
	t.Chdir(t.TempDir())
	out, errOut, code := axInspectCLI(t, "admin", "--json")
	if code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("exit %d %s: %q", code, errOut, out)
	}
	if !slices.Contains(axInspectSections, "admin") {
		t.Fatal("admin is not a section")
	}
}

// goldenDir is testdata/admin of this package, found before a test changes
// directory.
var goldenRoot, _ = filepath.Abs(filepath.Join("testdata", "admin"))

func goldenDir(t *testing.T) string {
	t.Helper()
	if err := os.MkdirAll(goldenRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	return goldenRoot
}
