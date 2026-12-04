package admin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

var pageTpl = slot.Template{
	Fingerprint: slot.Fingerprint([]string{`<section class="page"><h1>`, `</h1><p class="who">`, `</p></section>`}, []slot.SlotKind{slot.Text, slot.Text}, []string{"", ""}),
	Statics:     []string{`<section class="page"><h1>`, `</h1><p class="who">`, `</p></section>`},
	Kinds:       []slot.SlotKind{slot.Text, slot.Text},
	Names:       []string{"", ""},
}

// reportPage is a custom page that greets the actor and toasts on "ping".
type reportPage struct{ Title, Who string }

func (v *reportPage) Mount(c *live.Ctx) error {
	v.Title, v.Who = "Weekly report", admin.Actor(c.Request().Context())
	return nil
}

func (v *reportPage) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: pageTpl, Dynamic: map[int]any{0: v.Title, 1: v.Who}}
}

func (v *reportPage) HandleEvent(c *live.Ctx, name string, _ json.RawMessage) error {
	if name != "ping" {
		return errors.New("unknown event")
	}
	return admin.Notify(c, admin.Success, "pong for "+admin.Actor(c))
}

// orderPage is a record page that shows its order through CurrentRecord.
type orderPage struct {
	res        *admin.Resource[order, string]
	Title, Who string
}

func (v *orderPage) Mount(c *live.Ctx) error {
	o, err := admin.CurrentRecord(c, v.res)
	if err != nil {
		return err
	}
	v.Title, v.Who = "Fulfill #"+o.Number, o.Buyer+" / "+admin.CurrentID(c)
	return nil
}

func (v *orderPage) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: pageTpl, Dynamic: map[int]any{0: v.Title, 1: v.Who}}
}

// pagesWorld is newWorld plus a custom page, a record page on orders, and
// palette search on both resources.
func pagesWorld(t *testing.T, opts ...admin.PanelOption) *world {
	t.Helper()
	w := newWorld(t, append([]admin.PanelOption{admin.WithClock(func() time.Time { return time.Date(2026, 12, 4, 18, 0, 0, 0, time.UTC) })}, opts...)...)
	return w
}

func TestDashboardWidgetsIsolateFailures(t *testing.T) {
	ok := admin.ValueMetric("revenue", "Gross revenue", func(context.Context, admin.Range) (admin.ValueResult, error) {
		return admin.ValueResult{Current: 14892000, Previous: 13042000}, nil
	}).Format(admin.FormatMoney("USD"))
	failing := admin.ValueMetric("broken", "Broken", func(context.Context, admin.Range) (admin.ValueResult, error) {
		return admin.ValueResult{}, errors.New("database is down")
	})
	panicking := admin.TrendMetric("panics", "Panics", func(context.Context, admin.Range) ([]admin.Point, error) {
		panic("widget bug")
	})
	secret := admin.ValueMetric("margin", "Margin", func(context.Context, admin.Range) (admin.ValueResult, error) {
		return admin.ValueResult{Current: 424242}, nil
	}).Can("order:see-margin")
	trend := admin.TrendMetric("orders_per_day", "Orders per day", func(_ context.Context, r admin.Range) ([]admin.Point, error) {
		return []admin.Point{{At: r.From, Value: 3}, {At: r.To.Add(-time.Hour), Value: 7}}, nil
	}).Bars()
	w := pagesWorld(t, admin.WithDashboard(ok, failing, panicking, secret, trend))

	res := w.c.As("vera").Get("/admin")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	for _, want := range []string{"$148,920.00", "+14.2%", "vs. $130,420.00", "This widget could not load.", `role="img"`, "<title id=\"w-orders_per_day-chart-t\">Orders per day</title>", "Daily avg"} {
		if !strings.Contains(res.Body, want) {
			t.Errorf("dashboard is missing %q", want)
		}
	}
	if n := strings.Count(res.Body, "This widget could not load."); n != 2 {
		t.Errorf("%d failed widgets, want 2", n)
	}
	if strings.Contains(res.Body, "424,242") || strings.Contains(res.Body, ">Margin<") {
		t.Error("a widget behind Can rendered for a subject without the permission")
	}
	if strings.Contains(res.Body, "style=") {
		t.Error("the dashboard renders a style attribute")
	}
	if body := w.c.As("ada").Get("/admin").Body; !strings.Contains(body, ">Margin<") {
		t.Error("the Can widget is missing for a subject with the permission")
	}

	l := w.c.As("vera").Live("/admin")
	f := l.Push("dash.range", map[string]any{"key": "7d"})
	if f.Err != nil || !strings.Contains(f.Raw, "compared to previous 7 days") {
		t.Fatalf("range switch: %+v", f)
	}
	if !strings.Contains(string(f.Events["admin:url"]), "range=7d") {
		t.Errorf("range switch did not update the URL: %s", f.Raw)
	}
}

func TestPaletteIsPermissionAndScopeFiltered(t *testing.T) {
	p := newSearchWorld(t)

	vera := p.c.As("vera").Live("/admin/_search")
	f := vera.Push("palette.search", map[string]any{"q": "10400"})
	if f.Err != nil || !strings.Contains(f.Raw, "#10400") || !strings.Contains(f.Raw, "/admin/orders/ord_100") {
		t.Fatalf("vera's search: %s", f.Raw)
	}
	if strings.Contains(f.Raw, "987654") {
		t.Error("a Sensitive value reached the palette")
	}

	pia := p.c.As("pia").Live("/admin/_search")
	f = pia.Push("palette.search", map[string]any{"q": "buyer"})
	if !strings.Contains(f.Raw, "buyer22@") || strings.Contains(f.Raw, "buyer21@") || strings.Contains(f.Raw, "buyer19@") {
		t.Errorf("pia, scoped to north, saw another partner's orders: %s", f.Raw)
	}

	oscar := p.c.As("oscar").Get("/admin/_search")
	wantStatus(t, oscar.Status, http.StatusForbidden, oscar.Body)

	nolist := p.c.As("nina").Live("/admin/_search")
	f = nolist.Push("palette.search", map[string]any{"q": "1040"})
	if strings.Contains(f.Raw, "#10400") || strings.Contains(f.Raw, "Orders") {
		t.Errorf("a subject without order:list searched orders: %s", f.Raw)
	}
	if !strings.Contains(f.Raw, "No results") {
		t.Errorf("want an empty result: %s", f.Raw)
	}

	f = vera.Push("palette.search", map[string]any{"q": "widg"})
	if !strings.Contains(f.Raw, "Go to") || !strings.Contains(f.Raw, "/admin/widgets") {
		t.Errorf("navigation entries do not match locally: %s", f.Raw)
	}
	f = vera.Push("palette.search", map[string]any{"q": "s3cr3t"})
	if strings.Contains(f.Raw, "Anchor") {
		t.Error("a field outside Searchable matched")
	}
}

func TestPaletteSearchesOnlyOptedInResources(t *testing.T) {
	p := newSearchWorld(t)
	f := p.c.As("ada").Live("/admin/_search").Push("palette.search", map[string]any{"q": "Anchor"})
	if strings.Contains(f.Raw, "/admin/widgets/1") {
		t.Errorf("widgets, without GlobalSearch, were searched: %s", f.Raw)
	}
}

type searchWorld struct{ c *admintest.Client }

func newSearchWorld(t *testing.T) searchWorld {
	t.Helper()
	w := newWorldWith(t, func(o *orderRepo, s *store) []admin.Registrable {
		var refunds []string
		return []admin.Registrable{orderResource(o, &refunds, admin.GlobalSearch(5)), widgetResource(s)}
	})
	return searchWorld{c: w.c}
}

func TestCustomPagesAndRecordPages(t *testing.T) {
	var orders *admin.Resource[order, string]
	w := newWorldWith(t, func(o *orderRepo, s *store) []admin.Registrable {
		var refunds []string
		orders = orderResource(o, &refunds)
		view := &orderPage{}
		orders.Pages(admin.RecordPage[order, string]("fulfill", "Fulfillment", func() live.Component { return &orderPage{res: view.res} }, admin.Can("order:fulfill")))
		view.res = orders
		return []admin.Registrable{
			orders, widgetResource(s),
			admin.CustomPage("report", "Weekly report", func() live.Component { return &reportPage{} }, admin.InGroup("Commerce"), admin.Icon("file-text"), admin.Can("report:view")),
			admin.CustomPage("help", "Help", func() live.Component { return &reportPage{} }, admin.Hidden()),
		}
	})

	res := w.c.As("ada").Get("/admin/pages/report")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	for _, want := range []string{"<h1>Weekly report</h1>", `<p class="who">ada</p>`, `class="crumbs"`, `href="/admin/pages/report"`, `data-f-endpoint="/admin/_search"`} {
		if !strings.Contains(res.Body, want) {
			t.Errorf("custom page is missing %q", want)
		}
	}
	if !strings.Contains(w.c.As("ada").Get("/admin").Body, `href="/admin/pages/report"`) {
		t.Error("the custom page is not in the sidebar")
	}
	if strings.Contains(w.c.As("ada").Get("/admin").Body, `href="/admin/pages/help"`) {
		t.Error("a Hidden page is in the sidebar")
	}
	res = w.c.As("vera").Get("/admin/pages/report")
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	if strings.Contains(w.c.As("vera").Get("/admin").Body, "/admin/pages/report") {
		t.Error("a page behind Can is in the sidebar of a subject without it")
	}
	wantStatus(t, w.c.As("ada").Get("/admin/pages/nope").Status, http.StatusNotFound, "")

	l := w.c.As("ada").Live("/admin/pages/report")
	f := l.Push("ping", nil)
	if !strings.Contains(string(f.Events["admin:toast"]), "pong for ada") {
		t.Errorf("Notify did not toast: %s", f.Raw)
	}

	res = w.c.As("ada").Get("/admin/orders/ord_100/fulfill")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	if !strings.Contains(res.Body, "<h1>Fulfill #10400</h1>") || !strings.Contains(res.Body, "buyer0@example.com / ord_100") {
		t.Errorf("record page body:\n%s", res.Body)
	}
	if !strings.Contains(res.Body, `href="/admin/orders/ord_100">#10400</a>`) {
		t.Error("the record page breadcrumbs do not name the record")
	}
	if !strings.Contains(w.c.As("ada").Get("/admin/orders/ord_100").Body, `href="/admin/orders/ord_100/fulfill"`) {
		t.Error("the detail view does not link its record page")
	}
	res = w.c.As("otto").Get("/admin/orders/ord_100/fulfill")
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	if strings.Contains(w.c.As("otto").Get("/admin/orders/ord_100").Body, "/fulfill") {
		t.Error("the detail view links a record page the subject may not open")
	}
	res = w.c.As("pia").Get("/admin/orders/ord_101/fulfill")
	if res.Status == http.StatusOK || strings.Contains(res.Body, "buyer1@") {
		t.Fatalf("pia (north) opened a south order's record page: %d", res.Status)
	}
	wantStatus(t, w.c.As("ada").Get("/admin/orders/nope/fulfill").Status, http.StatusNotFound, "")
}

func TestPagesAreValidated(t *testing.T) {
	err := admin.New("admin").Register(
		admin.CustomPage("Bad Slug", "", nil),
		admin.CustomPage("ok", "OK", func() live.Component { return &reportPage{} }),
		admin.CustomPage("ok", "Again", func() live.Component { return &reportPage{} }),
	)
	for _, want := range []string{`"Bad Slug" must match`, "needs a title", "has no view", `page "ok" is registered twice`} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Register error %v lacks %q", err, want)
		}
	}
	r := admin.NewResource("orders", &orderRepo{}).Key(func(o *order) string { return o.ID }).Title(func(o *order) string { return o.ID }).
		Pages(admin.RecordPage[order, string]("edit", "Edit", func() live.Component { return &reportPage{} }))
	if err := admin.New("admin").Register(r); err == nil || !strings.Contains(err.Error(), `"edit" is taken`) {
		t.Errorf("a record page named edit registered: %v", err)
	}
}

func TestPermissionsListPagesAndWidgets(t *testing.T) {
	w := newWorldWith(t, func(o *orderRepo, s *store) []admin.Registrable {
		return []admin.Registrable{admin.CustomPage("report", "Report", func() live.Component { return &reportPage{} }, admin.Can("report:view"))}
	}, admin.WithDashboard(admin.ValueMetric("m", "M", nil).Can("metric:see")))
	perms := w.panel.Permissions()
	for _, want := range []string{"report:view", "metric:see"} {
		found := false
		for _, p := range perms {
			found = found || string(p) == want
		}
		if !found {
			t.Errorf("Permissions() lacks %s: %v", want, perms)
		}
	}
}
