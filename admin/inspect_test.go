package admin_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/quiver"
)

type item struct {
	ID    int64  `db:"id"`
	Name  string `db:"name"`
	Notes string `db:"notes"`
}

type reindex struct{ ID int64 }

func (reindex) Kind() string { return "items.reindex" }

var (
	itemsT    = nock.T("items")
	itemID    = nock.NewCol[int64]("items", "id")
	itemName  = nock.NewCol[string]("items", "name")
	itemNotes = nock.NewCol[string]("items", "notes")
)

func itemResource(slug string, opts ...admin.NockOption) *admin.Resource[item, int64] {
	return admin.NewResource(slug, admin.NockRepo[item](itemsT, itemID, opts...), admin.Kind("item"), admin.Hidden()).
		Key(func(i *item) int64 { return i.ID }).
		Title(func(i *item) string { return i.Name }).
		Fields(
			admin.Text("name", admin.Get(func(i *item) string { return i.Name })).Col(itemName).Required().Sortable().Searchable(),
			admin.Text("notes", admin.Get(func(i *item) string { return i.Notes })).Col(itemNotes).Sensitive().HideFromIndex(),
		)
}

type inspectedPanel struct {
	ID, Path, Access string
	TxAudit          bool `json:"tx_audit"`
	Resources        []struct {
		Slug, Kind, Repo string
		IDType           string `json:"id_type"`
		ReadOnly         bool   `json:"read_only"`
		Scoped, Unscoped bool
		Fields           []struct {
			Name, Kind, Column, Can string
			ValueType               string `json:"value_type"`
			Sensitive, Sortable     bool
			Visibility              []string
		}
		Actions []struct {
			Key, Mode, Scope, Permission string
			JobKind                      string `json:"job_kind"`
			Inputs                       []string
		}
		Pages []struct{ Slug, Path, Can string }
	}
	Pages       []struct{ Slug, Path string }
	Widgets     []struct{ Key, Kind string }
	Permissions []string
	Routes      []string
	Diagnostics []struct{ Code, Severity, Message, Hint string }
}

func TestInspectJSONDescribesThePanelAndItsDiagnostics(t *testing.T) {
	w := newWorldWith(t, func(o *orderRepo, s *store) []admin.Registrable {
		var refunds []string
		orders := orderResource(o, &refunds)
		orders.Pages(admin.RecordPage[order, string]("fulfil", "Fulfil", func() live.Component { return &reportPage{} }))
		scoped := itemResource("scoped_items", admin.Scope(func(context.Context) (nock.Expr, error) { return itemName.Neq(""), nil }))
		scoped.Actions(admin.Action[item, int64, struct{}]("reindex", "Reindex").Bulk().JobKind("items.reindex").
			Queue(func(context.Context, []int64, struct{}, admin.RunInfo) (quiver.JobArgs, error) { return reindex{}, nil }))
		return []admin.Registrable{
			orders, widgetResource(s), itemResource("items"), itemResource("all_items", admin.Unscoped()), scoped,
			admin.CustomPage("report", "Report", func() live.Component { return &reportPage{} }),
		}
	}, admin.WithQueue(quiver.New(quiver.NewMemoryDriver())), admin.WithDashboard(admin.ValueMetric("n", "Count", func(context.Context, admin.Range) (admin.ValueResult, error) { return admin.ValueResult{}, nil })))

	b, err := w.panel.InspectJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), ":null") {
		t.Fatalf("inspect JSON holds null: %s", b)
	}
	var p inspectedPanel
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.ID != "admin" || p.Path != "/admin" || p.Access != "admin:access" || !p.TxAudit || len(p.Resources) != 5 {
		t.Fatalf("panel = %+v", p)
	}
	byName := map[string]int{}
	for i, r := range p.Resources {
		byName[r.Slug] = i
	}
	orders, items, scoped := p.Resources[byName["orders"]], p.Resources[byName["items"]], p.Resources[byName["scoped_items"]]
	if orders.Repo != "custom:*admin_test.orderRepo" || orders.IDType != "string" || !orders.ReadOnly {
		t.Errorf("orders = %+v", orders)
	}
	if items.Repo != "nock:items" || items.IDType != "int64" || items.ReadOnly || items.Scoped || items.Unscoped {
		t.Errorf("items = %+v", items)
	}
	if !scoped.Scoped || !p.Resources[byName["all_items"]].Unscoped {
		t.Error("Scope and Unscoped are not reported")
	}
	name, notes := items.Fields[0], items.Fields[1]
	if name.Column != "items.name" || name.ValueType != "string" || !name.Sortable || !slices.Equal(name.Visibility, []string{"index", "detail", "forms", "create"}) {
		t.Errorf("name field = %+v", name)
	}
	if !notes.Sensitive || notes.Can != "" || slices.Contains(notes.Visibility, "index") {
		t.Errorf("notes field = %+v", notes)
	}
	margin := orders.Fields[4]
	if margin.Name != "margin" || margin.Can != "order:see-margin" || margin.Column != "" {
		t.Errorf("margin field = %+v", margin)
	}
	if a := scoped.Actions[0]; a.Key != "reindex" || a.Mode != "queued" || a.Scope != "bulk" || a.JobKind != "items.reindex" || a.Permission != "item:reindex" {
		t.Errorf("reindex action = %+v", a)
	}
	if a := orders.Actions[0]; a.Mode != "sync" || a.Scope != "row" || a.Permission != "order:refund" || a.JobKind != "" {
		t.Errorf("refund action = %+v", a)
	}
	if len(orders.Pages) != 1 || orders.Pages[0].Path != "/admin/orders/{id}/fulfil" || orders.Pages[0].Can != "" {
		t.Errorf("record pages = %+v", orders.Pages)
	}
	if len(p.Pages) != 1 || p.Pages[0].Path != "/admin/pages/report" || len(p.Widgets) != 1 || p.Widgets[0].Kind != "value" {
		t.Errorf("pages %+v widgets %+v", p.Pages, p.Widgets)
	}
	for _, want := range []string{"/admin/_search", "/admin/items/new", "/admin/orders/{id}/fulfil", "/admin/pages/report", "/admin/scoped_items/{id}/actions/{action}"} {
		if !slices.Contains(p.Routes, want) {
			t.Errorf("routes lack %s: %v", want, p.Routes)
		}
	}
	if slices.Contains(p.Routes, "/admin/orders/new") {
		t.Error("a read-only resource lists a create route")
	}
	if !slices.Contains(p.Permissions, "item:reindex") || !slices.Contains(p.Permissions, "order:see-margin") {
		t.Errorf("permissions = %v", p.Permissions)
	}

	var got []string
	for _, d := range p.Diagnostics {
		if d.Severity != "warning" || d.Hint == "" {
			t.Errorf("diagnostic %+v", d)
		}
		got = append(got, d.Code+" "+d.Message)
	}
	want := []string{
		`W0704 panel "admin": resource "items": Sensitive field "notes" has no Can`,
		`W0708 panel "admin" (access "admin:access"): resource "items" lists every row of items`,
		`W0704 panel "admin": resource "all_items": Sensitive field "notes" has no Can`,
		`W0704 panel "admin": resource "scoped_items": Sensitive field "notes" has no Can`,
		`W0709 panel "admin": record page "fulfil" of "orders" has no Can`,
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(g string) bool { return strings.HasPrefix(g, w) }) {
			t.Errorf("diagnostics lack %q:\n%s", w, strings.Join(got, "\n"))
		}
	}
	if len(got) != len(want) {
		t.Errorf("%d diagnostics, want %d:\n%s", len(got), len(want), strings.Join(got, "\n"))
	}
}

func TestPanelWithWildcardAccessNeedsNoScope(t *testing.T) {
	w := newWorldWith(t, func(*orderRepo, *store) []admin.Registrable {
		return []admin.Registrable{itemResource("items")}
	}, admin.WithAccess("*"))
	b, err := w.panel.InspectJSON()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "W0708") {
		t.Fatalf("a superuser-only panel got W0708: %s", b)
	}
}

func TestJobKindWithoutQueueIsRefused(t *testing.T) {
	err := admin.New("x").Register(itemResource("items").Actions(admin.Action[item, int64, struct{}]("touch", "Touch").JobKind("items.touch").
		Run(func(context.Context, []*item, struct{}, admin.RunInfo) (admin.Result, error) { return nil, nil })))
	if err == nil || !strings.Contains(err.Error(), `action "touch" has JobKind without Queue`) {
		t.Fatalf("err = %v", err)
	}
}
