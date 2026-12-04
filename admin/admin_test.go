package admin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
)

func wantStatus(t *testing.T, got, want int, body string) {
	t.Helper()
	if got != want {
		t.Fatalf("status %d, want %d\n%.2000s", got, want, body)
	}
}

func TestUnauthenticatedPageRedirectsAndMutationIs401(t *testing.T) {
	w := newWorld(t)
	res := w.c.Get("/admin/orders?page=2")
	wantStatus(t, res.Status, http.StatusFound, res.Body)
	if loc := res.Header.Get("Location"); loc != "/login?next=%2Fadmin%2Forders%3Fpage%3D2" {
		t.Errorf("Location = %q", loc)
	}
	res = w.c.PostRaw("/admin/widgets/1/delete", url.Values{})
	wantStatus(t, res.Status, http.StatusUnauthorized, res.Body)
}

func TestPanelAccessIsRequired(t *testing.T) {
	w := newWorld(t)
	for _, path := range []string{"/admin", "/admin/orders", "/admin/orders/ord_100"} {
		res := w.c.As("oscar").Get(path)
		wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	}
}

func TestResourcePermissionsGateRoutesAndNav(t *testing.T) {
	w := newWorld(t)
	vera := w.c.As("vera")
	res := vera.Get("/admin/widgets")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	if strings.Contains(res.Body, "/admin/widgets/new") {
		t.Error("index offers Create to a role without widget:create")
	}
	for _, path := range []string{"/admin/widgets/new", "/admin/widgets/1/edit"} {
		res := vera.Get(path)
		wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	}
	res = vera.Get("/admin/widgets/1")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	if strings.Contains(res.Body, "/admin/widgets/1/edit") || strings.Contains(res.Body, "/admin/widgets/1/delete") {
		t.Error("detail offers Edit or Delete without permission")
	}
	res = vera.Post("/admin/widgets/1/delete", nil)
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	if _, ok := w.store.widgets[1]; !ok {
		t.Fatal("forbidden delete removed the row")
	}
	if !hasEvent(w.rec.Events(), "admin.widget.delete", audit.Denied) {
		t.Errorf("denied delete was not audited: %+v", w.rec.Events())
	}
	nav := w.c.As("otto").Get("/admin").Body
	if !strings.Contains(nav, `href="/admin/orders"`) || !strings.Contains(nav, `href="/admin/widgets"`) {
		t.Error("nav misses resources the role may list")
	}
}

func hasEvent(evs []audit.Event, action string, outcome audit.Outcome) bool {
	return slices.ContainsFunc(evs, func(e audit.Event) bool { return e.Action == action && e.Outcome == outcome })
}

func TestLiveEventsAreReauthorized(t *testing.T) {
	w := newWorld(t)
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	subjects["otto"] = rbac.Subject{Roles: []string{"viewer"}}
	t.Cleanup(func() { subjects["otto"] = rbac.Subject{Roles: []string{"ops"}} })
	f := l.Push("form.save", map[string]any{"name": "Hijack"})
	if f.Err["code"] != "W0403" {
		t.Fatalf("event after losing widget:update: %+v", f)
	}
	if w.widget(1).Name != "Anchor" {
		t.Fatal("rejected event wrote the row")
	}
	if !hasEvent(w.rec.Events(), "admin.event", audit.Denied) {
		t.Errorf("rejected event was not audited: %+v", w.rec.Events())
	}
}

func TestRowScopeAndPolicy(t *testing.T) {
	w := newWorld(t)
	pia := w.c.As("pia")
	res := pia.Get("/admin/orders/ord_101")
	wantStatus(t, res.Status, http.StatusNotFound, res.Body)
	res = pia.Get("/admin/orders/ord_100")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	if strings.Contains(pia.Get("/admin/orders?per=100").Body, "south") {
		t.Error("scoped index leaked another partner's rows")
	}

	pol, _ := rbac.NewPolicy(roles...)
	pol.RegisterResource("order", func(_ context.Context, s rbac.Subject, _ rbac.Permission, res any) error {
		if o, ok := res.(*order); ok && o.Status == "refunded" && !slices.Contains(s.Roles, "admin") {
			return rbac.ErrForbidden
		}
		return nil
	})
	w = newWorld(t, admin.WithPolicy(pol))
	res = w.c.As("otto").Get("/admin/orders/ord_102")
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	res = w.c.As("ada").Get("/admin/orders/ord_102")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
}

func TestCanHiddenFieldNeverRenders(t *testing.T) {
	w := newWorld(t)
	const sentinel = "$9,876,5"
	for _, path := range []string{"/admin/orders", "/admin/orders/ord_100"} {
		body := w.c.As("otto").Get(path).Body
		if strings.Contains(body, sentinel) || strings.Contains(body, "Margin") {
			t.Errorf("%s shows the margin to a role without order:see-margin", path)
		}
		if !strings.Contains(w.c.As("ada").Get(path).Body, sentinel) {
			t.Errorf("%s hides the margin from a role that may see it", path)
		}
	}
	l := w.c.As("otto").Live("/admin/orders")
	l.Push("index.sort", map[string]any{"key": "total"})
	l.Push("index.page", map[string]any{"page": 2})
	for _, f := range l.Frames {
		if strings.Contains(f, sentinel) {
			t.Fatalf("Live frame leaked the margin: %.300s", f)
		}
	}
	body := w.c.As("otto").Get("/admin/widgets/1/edit").Body
	if strings.Contains(body, "s3cr3t-sentinel") || strings.Contains(body, `name="secret"`) {
		t.Error("edit form shows a Can-hidden field")
	}
}

func TestSubmittingHiddenOrReadOnlyFieldIsRejected(t *testing.T) {
	w := newWorld(t)
	for _, field := range []string{"secret", "version", "nope"} {
		l := w.c.As("otto").Live("/admin/widgets/1/edit")
		f := l.Push("form.save", map[string]any{"name": "Changed", field: "x"})
		if f.Err["code"] != "W6005" {
			t.Fatalf("%s: submission was not refused: %+v", field, f)
		}
		if got := w.widget(1); got.Name != "Anchor" || got.Secret != "s3cr3t-sentinel" {
			t.Fatalf("%s: refused submission wrote %+v", field, got)
		}
	}
	if !hasEvent(w.rec.Events(), "admin.widget.update", audit.Denied) {
		t.Errorf("refused submission was not audited: %+v", w.rec.Events())
	}
}

func TestCSRFIsRequiredForMutations(t *testing.T) {
	w := newWorld(t)
	otto := w.c.As("otto")
	otto.Get("/admin/widgets/1")
	res := otto.PostRaw("/admin/widgets/1/delete", url.Values{"_csrf": {"forged"}})
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	res = otto.PostRaw("/admin/widgets/1/delete", url.Values{})
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	if _, ok := w.store.widgets[1]; !ok {
		t.Fatal("delete without a valid CSRF token removed the row")
	}
	res = otto.Post("/admin/widgets/1/delete", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if _, ok := w.store.widgets[1]; ok {
		t.Fatal("delete with a valid token kept the row")
	}
	if !hasEvent(w.store.Events(), "admin.widget.delete", audit.Success) {
		t.Errorf("delete was not audited in the transaction: %+v", w.store.Events())
	}
}

func TestStandalonePanelNeedsCSRF(t *testing.T) {
	pol, _ := rbac.NewPolicy(roles...)
	p := admin.New("admin", admin.WithPolicy(pol), admin.WithSubject(func(context.Context, string) (rbac.Subject, error) { return rbac.Subject{}, nil }), admin.WithAuth(nil))
	defer func() {
		if r := recover(); r == nil || !strings.Contains(r.(error).Error(), "WithCSRFSecret") {
			t.Fatalf("Handler without CSRF: %v", r)
		}
	}()
	p.Handler()
}

func TestEditSavesOnlyChangedFieldsAndAudits(t *testing.T) {
	w := newWorld(t)
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	f := l.Push("form.save", map[string]any{
		"name": "Anchor XL", "sku": "ANC-1", "price_cents": "1,299.50", "kind": "bolt", "variant": "m4",
		"tags": []string{"steel"}, "notes": "", "meta": "",
	})
	if f.Redirect != "/admin/widgets/1?n=updated" {
		t.Fatalf("save: %+v", f)
	}
	got := w.widget(1)
	if got.Name != "Anchor XL" || got.PriceCents != 129950 {
		t.Fatalf("saved %+v", got)
	}
	if last := w.store.changes[len(w.store.changes)-1]; !slices.Equal(last, []string{"name", "price_cents"}) {
		t.Errorf("Changes = %v, want only the edited fields", last)
	}
	evs := w.store.Events()
	if len(evs) != 1 || evs[0].Action != "admin.widget.update" || evs[0].Actor != "otto" || evs[0].Resource != "widget/1" {
		t.Fatalf("audit = %+v", evs)
	}
	b, _ := json.Marshal(evs[0].Metadata)
	if want := `{"after":{"price_cents":129950},"before":{"price_cents":1250},"changed":["name","price_cents"],"panel":"admin"}`; string(b) != want {
		t.Errorf("metadata = %s\nwant       %s", b, want)
	}
	res := w.c.As("otto").Get("/admin/widgets/1?n=updated")
	if !strings.Contains(res.Body, "Widget saved.") || !strings.Contains(res.Body, "$1,299.50") {
		t.Error("detail after save misses the notice or the new price")
	}
}

func TestValidationErrorsRenderInline(t *testing.T) {
	w := newWorld(t)
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	f := l.Push("form.save", map[string]any{"name": "", "sku": "bad sku", "price_cents": "1.234", "kind": "bolt", "variant": "m4"})
	if f.Redirect != "" || f.Err != nil {
		t.Fatalf("invalid save: %+v", f)
	}
	for _, msg := range []string{"is required", "is not in the expected format", "must have at most 2 decimal places", "Check the highlighted fields."} {
		if !strings.Contains(f.Raw, msg) {
			t.Errorf("diff misses %q: %.600s", msg, f.Raw)
		}
	}
	if w.widget(1).Name != "Anchor" || len(w.store.Events()) != 0 {
		t.Fatal("invalid save wrote or audited")
	}
}

func TestCreate(t *testing.T) {
	w := newWorld(t)
	l := w.c.As("otto").Live("/admin/widgets/new")
	f := l.Push("form.save", map[string]any{"name": "Bracket", "price_cents": "3", "kind": "nut", "variant": "wing", "tags": []string{"zinc", "zinc", "small"}, "active": "true", "extra": "boxed", "meta": `{"bin":"A4"}`})
	if f.Redirect != "/admin/widgets/2?n=created" {
		t.Fatalf("create: %+v", f)
	}
	got := w.widget(2)
	if got.Name != "Bracket" || got.PriceCents != 300 || !got.Active || got.Variant != "wing" || got.Extra != "boxed" ||
		!slices.Equal(got.Tags, []string{"zinc", "small"}) || string(got.Meta) != `{"bin":"A4"}` {
		t.Fatalf("created %+v", got)
	}
	if !hasEvent(w.store.Events(), "admin.widget.create", audit.Success) || w.store.Events()[0].Resource != "widget/2" {
		t.Errorf("create audit = %+v", w.store.Events())
	}
}

func TestDependsOnIsEvaluatedOnTheServer(t *testing.T) {
	w := newWorld(t)
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	if strings.Contains(l.HTML, `name="extra"`) {
		t.Fatal("extra is visible while active is off")
	}
	if !strings.Contains(l.HTML, `data-dep`) {
		t.Error("dependency sources are not marked for the client")
	}
	f := l.Push("form.change", map[string]any{"name": "Anchor", "kind": "nut", "variant": "m4", "active": "true"})
	if !strings.Contains(f.Raw, "no longer available") || !strings.Contains(f.Raw, "Wing") || strings.Contains(f.Raw, "M6") {
		t.Errorf("variant options did not follow kind: %.800s", f.Raw)
	}
	if !strings.Contains(f.Raw, `extra`) {
		t.Errorf("extra did not appear when active turned on: %.800s", f.Raw)
	}
	f = l.Push("form.save", map[string]any{"name": "Anchor", "kind": "nut", "variant": "m4", "active": "true", "extra": "x"})
	if f.Redirect != "" || !strings.Contains(f.Raw, "is not one of the choices") {
		t.Fatalf("saved a variant outside the kind's options: %.600s", f.Raw)
	}
	if got := w.widget(1); got.Kind != "bolt" || got.Variant != "m4" {
		t.Fatalf("invalid dependent value was written: %+v", got)
	}
	f = l.Push("form.save", map[string]any{"name": "Anchor", "kind": "nut", "variant": "wing", "active": "true", "extra": "x"})
	if f.Redirect == "" {
		t.Fatalf("valid dependent save: %.600s", f.Raw)
	}
	if got := w.widget(1); got.Kind != "nut" || got.Variant != "wing" || got.Extra != "x" || !got.Active {
		t.Fatalf("saved %+v", got)
	}
}

func TestTxAuditIsAtomic(t *testing.T) {
	w := newWorld(t)
	w.store.failAud = true
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	f := l.Push("form.save", map[string]any{"name": "Anchor 2", "kind": "bolt", "variant": "m4"})
	if f.Redirect != "" || !strings.Contains(f.Raw, "Could not save") {
		t.Fatalf("save with a failing audit: %+v", f)
	}
	if w.widget(1).Name != "Anchor" {
		t.Fatal("audit failure did not roll the write back")
	}
	w.store.failAud, w.store.failW = false, true
	l.Push("form.save", map[string]any{"name": "Anchor 3", "kind": "bolt", "variant": "m4"})
	if evs := w.store.Events(); len(evs) != 0 {
		t.Fatalf("failed write left audit events: %+v", evs)
	}
	if !hasEvent(w.rec.Events(), "admin.widget.update", audit.Failure) {
		t.Errorf("failure was not reported to the post-commit recorder: %+v", w.rec.Events())
	}
}

func TestConflictIsShownNotOverwritten(t *testing.T) {
	w := newWorld(t)
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	w.store.mu.Lock()
	wd := w.store.widgets[1]
	wd.Locked = true
	w.store.widgets[1] = wd
	w.store.mu.Unlock()
	f := l.Push("form.save", map[string]any{"name": "Mine", "kind": "bolt", "variant": "m4"})
	if !strings.Contains(f.Raw, "changed by someone else") || !strings.Contains(f.Raw, "/admin/widgets/1/edit") {
		t.Fatalf("conflict: %.600s", f.Raw)
	}
	if w.widget(1).Name != "Anchor" {
		t.Fatal("conflicting save overwrote the row")
	}
}

func TestIndexSearchSortPaginationAndURLState(t *testing.T) {
	w := newWorld(t)
	otto := w.c.As("otto")
	res := otto.Get("/admin/orders?sort=-total&page=2&per=5")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	if !strings.Contains(res.Body, "Showing 6–10 of 23") || !strings.Contains(res.Body, "2 / 5") {
		t.Errorf("dead render ignores URL state: %s", regexp.MustCompile(`Showing[^<]*`).FindString(res.Body))
	}
	if i, j := strings.Index(res.Body, "10417"), strings.Index(res.Body, "10416"); i < 0 || j < 0 || i > j {
		t.Error("rows are not sorted by total descending")
	}
	l := otto.Live("/admin/orders")
	f := l.Push("index.search", map[string]any{"q": "buyer2"})
	if !strings.Contains(string(f.Events["admin:url"]), `/admin/orders?q=buyer2`) {
		t.Errorf("search url event = %s", f.Events["admin:url"])
	}
	if !strings.Contains(f.Raw, `"10402"`) || !strings.Contains(f.Raw, `"kc":4`) || !strings.Contains(f.Raw, "Showing 1–4 of 4") {
		t.Errorf("search results wrong: %s", f.Raw)
	}
	l.Push("index.search", map[string]any{"q": ""})
	f = l.Push("index.sort", map[string]any{"key": "total"})
	if !strings.Contains(string(f.Events["admin:url"]), `sort=total`) {
		t.Errorf("sort url = %s", f.Events["admin:url"])
	}
	f = l.Push("index.sort", map[string]any{"key": "number", "add": true})
	if !strings.Contains(string(f.Events["admin:url"]), `sort=total%2Cnumber`) {
		t.Errorf("multi-column sort url = %s", f.Events["admin:url"])
	}
	f = l.Push("index.sort", map[string]any{"key": "margin"})
	if strings.Contains(string(f.Events["admin:url"]), "margin") {
		t.Error("sort accepted a key the subject cannot see")
	}
	f = l.Push("index.page", map[string]any{"page": 3})
	if !strings.Contains(string(f.Events["admin:url"]), "page=3") || !strings.Contains(f.Raw, "Showing 21–23 of 23") {
		t.Errorf("page 3: %s", f.Events["admin:url"])
	}
}

func TestActionGates(t *testing.T) {
	w := newWorld(t)
	vera, otto := w.c.As("vera"), w.c.As("otto")
	if strings.Contains(vera.Get("/admin/orders/ord_100").Body, "/actions/refund") {
		t.Error("action offered without order:refund")
	}
	res := vera.Post("/admin/orders/ord_100/actions/refund", nil)
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	res = otto.Post("/admin/orders/ord_101/actions/refund", nil)
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	if len(w.refund) != 0 {
		t.Fatal("refused action ran")
	}
	res = otto.Post("/admin/orders/ord_100/actions/refund", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if !slices.Equal(w.refund, []string{"ord_100"}) {
		t.Fatalf("refunds = %v", w.refund)
	}
	if body := otto.Get(res.Header.Get("Location")).Body; !strings.Contains(body, "Refunded #10400") {
		t.Error("action toast missing after redirect")
	}
	if !hasEvent(w.rec.Events(), "admin.order.refund", audit.Denied) {
		t.Errorf("denied action not audited: %+v", w.rec.Events())
	}
	if !hasEvent(w.store.Events(), "admin.order.refund", audit.Success) && !hasEvent(w.rec.Events(), "admin.order.refund", audit.Success) {
		t.Error("successful action not audited")
	}
}

func TestRegisterReportsEveryDefinitionError(t *testing.T) {
	pol, _ := rbac.NewPolicy(roles...)
	p := admin.New("admin", admin.WithPolicy(pol))
	r := admin.NewResource("things", &orderRepo{}, admin.RequireTxAudit()).
		Key(func(o *order) string { return o.ID }).
		Fields(
			admin.Money("price", admin.Get(func(o *order) int64 { return o.TotalCents }), "XYZ"),
			admin.Text("a", admin.Get(func(o *order) string { return o.ID })).DependsOn("missing"),
			admin.Text("b", admin.Get(func(o *order) string { return o.ID })).Sensitive().AuditValues(),
			admin.Text("b", admin.Get(func(o *order) string { return o.ID })),
		)
	err := p.Register(r, orderResource(&orderRepo{}, nil), orderResource(&orderRepo{}, nil))
	if err == nil {
		t.Fatal("Register accepted broken definitions")
	}
	for _, want := range []string{"Title is required", "XYZ", "unknown field \"missing\"", "both Sensitive and AuditValues", "duplicate field \"b\"", "RequireTxAudit", "registered twice"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error misses %q:\n%v", want, err)
		}
	}
}

func TestThemeTokensAreValidatedAndHashed(t *testing.T) {
	for _, bad := range []admin.Theme{
		{Tokens: map[string]string{"--admin-canvas": "red;}body{display:none"}},
		{Tokens: map[string]string{"--admin-canvas": "url(https://evil.example/x)"}},
		{Tokens: map[string]string{"color": "red"}},
		{Accent: "red"},
		{Stylesheets: []string{"https://cdn.example/x.css"}},
	} {
		pol, _ := rbac.NewPolicy(roles...)
		p := admin.New("admin", admin.WithTheme(bad), admin.WithPolicy(pol), admin.WithSubject(func(context.Context, string) (rbac.Subject, error) { return rbac.Subject{}, nil }))
		if err := p.Adopt(nil); err == nil || !strings.Contains(err.Error(), "theme") {
			t.Errorf("theme %+v accepted: %v", bad, err)
		}
	}
	w := newWorld(t, admin.WithTheme(admin.Theme{Accent: "#0e7490", AccentDark: "#22d3ee", Tokens: map[string]string{"--admin-radius": "4px"}}))
	page := w.c.As("ada").Get("/admin/widgets/1").Body
	href := regexp.MustCompile(`href="(/admin/_assets/theme\.[0-9a-f]{10}\.css)"`).FindStringSubmatch(page)
	if href == nil {
		t.Fatal("page does not link a hashed theme.css")
	}
	css := w.c.Get(href[1])
	wantStatus(t, css.Status, http.StatusOK, css.Body)
	if css.Body != ":root{--admin-accent:light-dark(#0e7490, #22d3ee);--admin-on-accent:light-dark(#ffffff, #09090b);--admin-radius:4px;}\n" {
		t.Errorf("theme.css = %q", css.Body)
	}
	if !strings.Contains(css.Header.Get("Cache-Control"), "immutable") {
		t.Error("theme.css is not immutable")
	}
	for _, path := range []string{"/admin", "/admin/orders", "/admin/orders/ord_100", "/admin/widgets/1/edit", "/admin/widgets/new"} {
		body := w.c.As("ada").Get(path).Body
		if regexp.MustCompile(`(?i)<[^>]+\sstyle=`).MatchString(body) || strings.Contains(body, "<style") {
			t.Errorf("%s has an inline style", path)
		}
	}
}

func TestStrictCSPHeaders(t *testing.T) {
	w := newWorld(t)
	res := w.c.As("ada").Get("/admin/orders")
	csp := res.Header.Get("Content-Security-Policy")
	for _, want := range []string{"style-src 'self'", "script-src 'self' 'nonce-", "frame-ancestors 'none'", "base-uri 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q misses %q", csp, want)
		}
	}
	if strings.Contains(csp, "unsafe-") {
		t.Errorf("CSP allows unsafe sources: %s", csp)
	}
	nonce := regexp.MustCompile(`'nonce-([^']+)'`).FindStringSubmatch(csp)[1]
	for _, tag := range regexp.MustCompile(`<script[^>]*>`).FindAllString(res.Body, -1) {
		if !strings.Contains(tag, `nonce="`+nonce+`"`) {
			t.Errorf("script without the request nonce: %s", tag)
		}
	}
	if !strings.Contains(res.Body, "alpine") {
		t.Error("page does not load Alpine")
	}
}

func TestPermissionsListsEveryCheck(t *testing.T) {
	w := newWorld(t)
	got := w.panel.Permissions()
	for _, want := range []rbac.Permission{"admin:access", "order:list", "order:view", "order:refund", "order:see-margin", "widget:create", "widget:delete", "widget:see-secret"} {
		if !slices.Contains(got, want) {
			t.Errorf("Permissions() misses %s: %v", want, got)
		}
	}
	if slices.Contains(got, "order:create") {
		t.Error("read-only resource lists order:create")
	}
}

func TestReadOnlyResourceHasNoWriteRoutes(t *testing.T) {
	w := newWorld(t)
	for _, path := range []string{"/admin/orders/new", "/admin/orders/ord_100/edit"} {
		res := w.c.As("ada").Get(path)
		wantStatus(t, res.Status, http.StatusNotFound, res.Body)
	}
}

func TestTxHelpers(t *testing.T) {
	if err := admin.Tx(context.Background(), func(context.Context, any) error { return nil }); err == nil {
		t.Error("Tx outside a panel request succeeded")
	}
	if admin.Exec(context.Background()) != nil {
		t.Error("Exec outside a panel request is not nil")
	}
	if !errors.Is(admin.ErrNotFound, admin.ErrNotFound) {
		t.Fatal("ErrNotFound")
	}
}

func TestTransactionalActionIsCheckedWhenMounted(t *testing.T) {
	pol, _ := rbac.NewPolicy(roles...)
	void := admin.Action[order, string, struct{}]("void", "Void").Transactional().
		Run(func(context.Context, []*order, struct{}, admin.RunInfo) (admin.Result, error) { return nil, nil })
	p := admin.New("admin", admin.WithPolicy(pol), admin.WithSubject(admintest.Subjects(subjects)), admin.WithAuth(admintest.Auth()))
	if err := p.Register(orderResource(&orderRepo{}, new([]string)).Actions(void)); err != nil {
		t.Fatalf("Register before the host hands over a database: %v", err)
	}
	if err := p.Adopt(nil); err == nil || !strings.Contains(err.Error(), `action "void" is Transactional`) {
		t.Fatalf("Adopt with no transaction runner: %v", err)
	}
}
