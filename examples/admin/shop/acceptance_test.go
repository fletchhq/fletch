package shop_test

import (
	"context"
	"database/sql"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/testkit"
)

var _ fletch.AdminPanel = (*admin.Panel)(nil)

var subjects = map[string]rbac.Subject{
	"olive": {Roles: []string{"owner"}, Attrs: map[string]any{"name": "Olive Owner"}},
	"max":   {Roles: []string{"manager"}, Attrs: map[string]any{"name": "Max Manager"}},
	"cleo":  {Roles: []string{"clerk"}},
	"cass":  {Roles: []string{"customer"}},
	"nora":  {Roles: []string{"manager"}, Attrs: map[string]any{"vendor": "north", "partner": "north"}},
}

const csrfSecret = "shop-acceptance-csrf-secret-0123456789"

type shopDB interface {
	fletch.NockDB
}

type env struct {
	t   *testing.T
	db  shopDB
	sql *sql.DB
	d   nock.Dialect
	c   *admintest.Client
}

func backends(t *testing.T, fn func(t *testing.T, e *env)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := sqlite.Memory(t)
		fn(t, newEnv(t, db, db.StdDB(), nock.SQLite))
	})
	t.Run("postgres", func(t *testing.T) {
		std := testkit.Postgres(t)
		fn(t, newEnv(t, nock.Wrap(std, nock.Postgres), std, nock.Postgres))
	})
}

func newEnv(t *testing.T, db shopDB, std *sql.DB, d nock.Dialect) *env {
	t.Helper()
	ctx := context.Background()
	if err := shop.Migrate(ctx, std, d); err != nil {
		t.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		t.Fatal(err)
	}
	panel, err := shop.NewPanel(std, d,
		admin.WithSubject(admintest.Subjects(subjects)),
		admin.WithSubjectTTL(0),
		admin.WithLoginURL("/login"),
	)
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte(csrfSecret))
	if err != nil {
		t.Fatal(err)
	}
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(admintest.Auth()))
	app.Use(csrf)
	if err := fletch.MountAdmin(app, panel); err != nil {
		t.Fatal(err)
	}
	return &env{t: t, db: db, sql: std, d: d, c: admintest.New(t, app.Handler())}
}

func wantStatus(t *testing.T, res *admintest.Response, want int) {
	t.Helper()
	if res.Status != want {
		t.Fatalf("status %d, want %d\n%.1500s", res.Status, want, res.Body)
	}
}

func (e *env) q(query string) string {
	e.t.Helper()
	if e.d == nock.Postgres {
		n := 0
		var b strings.Builder
		for _, r := range query {
			if r == '?' {
				n++
				b.WriteString("$" + string(rune('0'+n)))
				continue
			}
			b.WriteRune(r)
		}
		query = b.String()
	}
	return query
}

func (e *env) scalar(query string, args ...any) string {
	e.t.Helper()
	var s sql.NullString
	if err := e.sql.QueryRow(e.q(query), args...).Scan(&s); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
	return s.String
}

func (e *env) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.sql.Exec(e.q(query), args...); err != nil {
		e.t.Fatalf("%s: %v", query, err)
	}
}

func (e *env) audits(action, outcome string) int {
	e.t.Helper()
	var n int
	if err := e.sql.QueryRow(e.q(`SELECT count(*) FROM fletch_audit_log WHERE action = ? AND outcome = ?`), action, outcome).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestProductsCRUDOnNock(t *testing.T) {
	backends(t, func(t *testing.T, e *env) {
		t.Helper()

		max := e.c.As("max")

		l := max.Live("/admin/products/new")
		f := l.Push("form.save", map[string]any{
			"name": "Spring washer", "sku": "SPW-8", "status": "active", "category": "fasteners",
			"price_cents": "0.45", "stock": "500", "active": "true", "launch_on": "2027-01-15",
			"tags": []string{"zinc", "m8"}, "attributes": `{"finish":"zinc"}`, "description": "Locks *nuts*.\n\nM8 only.",
		})
		if !strings.HasPrefix(f.Redirect, "/admin/products/5") {
			t.Fatalf("create: %+v", f)
		}
		if got := e.scalar(`SELECT name || '|' || sku || '|' || price_cents || '|' || stock FROM products WHERE id = 5`); got != "Spring washer|SPW-8|45|500" {
			t.Fatalf("created row = %q", got)
		}
		if !strings.Contains(e.scalar(`SELECT tags FROM products WHERE id = 5`), `"m8"`) ||
			!strings.Contains(e.scalar(`SELECT attributes FROM products WHERE id = 5`), "finish") {
			t.Fatal("JSON fields were not stored")
		}
		if e.audits("admin.product.create", "success") != 1 {
			t.Fatal("create was not audited in the transaction")
		}

		detail := max.Get("/admin/products/5").Body
		for _, want := range []string{"Spring washer", "$0.45", "<p>M8 only.</p>", "zinc"} {
			if !strings.Contains(detail, want) {
				t.Errorf("detail misses %q", want)
			}
		}

		idx := max.Get("/admin/products?q=anchor").Body
		if !strings.Contains(idx, "Anchor bolt") || strings.Contains(idx, "Hex nut") {
			t.Error("search did not filter products")
		}
		idx = max.Get("/admin/products?sort=-price_cents").Body
		if i, j := strings.Index(idx, "Torque wrench"), strings.Index(idx, "Hex nut"); i < 0 || j < 0 || i > j {
			t.Error("sort by price descending is wrong")
		}
		il := max.Live("/admin/products")
		if f := il.Push("index.sort", map[string]any{"key": "stock"}); !strings.Contains(string(f.Events["admin:url"]), "sort=stock") {
			t.Errorf("sort URL state: %s", f.Events["admin:url"])
		}

		l = max.Live("/admin/products/5/edit")
		if f := l.Push("form.preview", map[string]any{"field": "description", "text": "Hi <b>"}); !strings.Contains(string(f.Events["admin:preview"]), `\u003cp\u003eHi \u0026lt;b\u0026gt;\u003c/p\u003e`) {
			t.Errorf("preview event: %s", f.Raw)
		}
		f = l.Push("form.save", map[string]any{
			"name": "Spring washer M8", "sku": "SPW-8", "status": "active", "category": "fasteners",
			"price_cents": "0.50", "stock": "500", "active": "true", "launch_on": "2027-01-15",
			"tags": []string{"zinc", "m8"}, "attributes": `{"finish":"zinc"}`, "description": "Locks *nuts*.\n\nM8 only.",
		})
		if f.Redirect == "" {
			t.Fatalf("update: %+v", f)
		}
		if got := e.scalar(`SELECT name || '|' || price_cents FROM products WHERE id = 5`); got != "Spring washer M8|50" {
			t.Fatalf("updated row = %q", got)
		}
		meta := e.scalar(`SELECT metadata FROM fletch_audit_log WHERE action = 'admin.product.update' AND outcome = 'success'`)
		for _, want := range []string{"name", "price_cents", `"before"`, "45", "50"} {
			if !strings.Contains(meta, want) {
				t.Errorf("update audit metadata %s lacks %s", meta, want)
			}
		}

		wantStatus(t, max.Post("/admin/products/5/delete", nil), http.StatusSeeOther)
		if e.scalar(`SELECT count(*) FROM products WHERE id = 5`) != "0" {
			t.Fatal("delete kept the row")
		}
		if e.audits("admin.product.delete", "success") != 1 {
			t.Fatal("delete was not audited")
		}

		l = max.Live("/admin/categories/new")
		if f := l.Push("form.save", map[string]any{"slug": "paint", "name": "Paint"}); f.Redirect == "" {
			t.Fatalf("category create: %+v", f)
		}
		if e.scalar(`SELECT name FROM categories WHERE slug = 'paint'`) != "Paint" {
			t.Fatal("category not created")
		}
	})
}

func TestOrdersOnCustomRepository(t *testing.T) {
	backends(t, func(t *testing.T, e *env) {
		t.Helper()

		max := e.c.As("max")
		res := max.Get("/admin/orders?sort=-total&per=10&page=2")
		wantStatus(t, res, http.StatusOK)
		if !strings.Contains(res.Body, "11–20 of 23") && !strings.Contains(res.Body, "11-20 of 23") {
			t.Errorf("page 2 range missing:\n%.400s", res.Body[strings.Index(res.Body, "range"):])
		}
		res = max.Get("/admin/orders?q=buyer22")
		if !strings.Contains(res.Body, "10422") || strings.Contains(res.Body, "10421") {
			t.Error("search did not filter orders")
		}
		res = max.Get("/admin/orders/ord_102")
		wantStatus(t, res, http.StatusOK)
		for _, want := range []string{"#10402", "Refunded", "$12.74", "Torque wrench"} {
			if !strings.Contains(res.Body, want) {
				t.Errorf("order detail misses %q", want)
			}
		}
		l := max.Live("/admin/orders")
		f := l.Push("index.search", map[string]any{"q": "buyer2"})
		if !strings.Contains(string(f.Events["admin:url"]), "q=buyer2") {
			t.Errorf("search URL state: %s", f.Events["admin:url"])
		}
		wantStatus(t, max.Get("/admin/orders/new"), http.StatusNotFound)
	})
}

func TestSixRBACLayers(t *testing.T) {
	backends(t, func(t *testing.T, e *env) {
		t.Helper()

		t.Run("unauthenticated", func(t *testing.T) {
			res := e.c.Get("/admin/products")
			wantStatus(t, res, http.StatusFound)
			if loc := res.Header.Get("Location"); loc != "/login?next=%2Fadmin%2Fproducts" {
				t.Errorf("Location = %q", loc)
			}
			// The app's CSRF middleware runs before the panel, so an anonymous
			// POST stops there; the panel's own 401 is covered in admin's tests.
			wantStatus(t, e.c.PostRaw("/admin/products/1/delete", url.Values{}), http.StatusForbidden)
			if e.scalar(`SELECT count(*) FROM products WHERE id = 1`) != "1" {
				t.Fatal("anonymous delete removed the row")
			}
		})
		t.Run("panel", func(t *testing.T) {
			for _, p := range []string{"/admin", "/admin/products", "/admin/products/1"} {
				wantStatus(t, e.c.As("cass").Get(p), http.StatusForbidden)
			}
		})
		t.Run("resource", func(t *testing.T) {
			cleo := e.c.As("cleo")
			if strings.Contains(cleo.Get("/admin/products").Body, "/admin/products/new") {
				t.Error("index offers Create without product:create")
			}
			for _, p := range []string{"/admin/products/new", "/admin/products/1/edit", "/admin/categories"} {
				wantStatus(t, cleo.Get(p), http.StatusForbidden)
			}
			wantStatus(t, cleo.Post("/admin/products/1/delete", nil), http.StatusForbidden)
			if e.scalar(`SELECT count(*) FROM products WHERE id = 1`) != "1" {
				t.Fatal("forbidden delete removed the row")
			}
			if e.audits("admin.product.delete", "denied") != 1 {
				t.Error("denied delete was not audited")
			}
			if strings.Contains(cleo.Get("/admin").Body, `href="/admin/categories"`) {
				t.Error("nav lists a resource the role may not list")
			}
		})
		t.Run("row", func(t *testing.T) {
			wantStatus(t, e.c.As("max").Get("/admin/products/4/edit"), http.StatusForbidden)
			wantStatus(t, e.c.As("max").Post("/admin/products/4/delete", nil), http.StatusForbidden)
			wantStatus(t, e.c.As("olive").Get("/admin/products/4/edit"), http.StatusOK)
		})
		t.Run("field", func(t *testing.T) {
			const cost = "$73.11"
			if strings.Contains(e.c.As("max").Get("/admin/products/3").Body, cost) {
				t.Error("cost shown without product:see-cost")
			}
			if !strings.Contains(e.c.As("olive").Get("/admin/products/3").Body, cost) {
				t.Error("cost hidden from the owner")
			}
			l := e.c.As("max").Live("/admin/products/3/edit")
			for _, fr := range l.Frames {
				if strings.Contains(fr, "7311") || strings.Contains(fr, "73.11") {
					t.Fatal("cost leaked in a Live frame")
				}
			}
			f := l.Push("form.save", map[string]any{"name": "Torque wrench", "sku": "TQW-1", "status": "draft", "category": "tools", "price_cents": "189.00", "stock": "4", "cost_cents": "0.01"})
			if !strings.Contains(f.Raw, "cannot change") {
				t.Fatalf("hidden field submission: %.600s", f.Raw)
			}
			if e.scalar(`SELECT cost_cents FROM products WHERE id = 3`) != "7311" {
				t.Fatal("hidden field was written")
			}
		})
		t.Run("action", func(t *testing.T) {
			if strings.Contains(e.c.As("cleo").Get("/admin/products/2").Body, "/actions/archive") {
				t.Error("action offered without product:archive")
			}
			wantStatus(t, e.c.As("cleo").Post("/admin/products/2/actions/archive", nil), http.StatusForbidden)
			if e.scalar(`SELECT status FROM products WHERE id = 2`) != "active" {
				t.Fatal("refused action ran")
			}
			res := e.c.As("max").Post("/admin/products/2/actions/archive", nil)
			wantStatus(t, res, http.StatusSeeOther)
			if e.scalar(`SELECT status FROM products WHERE id = 2`) != "archived" {
				t.Fatal("action did not run")
			}
			if e.audits("admin.product.archive", "success") != 1 || e.audits("admin.product.archive", "denied") != 1 {
				t.Error("action outcomes were not audited")
			}
		})
		t.Run("data scope", func(t *testing.T) {
			nora := e.c.As("nora")
			wantStatus(t, nora.Get("/admin/products/3"), http.StatusNotFound)
			wantStatus(t, nora.Get("/admin/products/3/edit"), http.StatusNotFound)
			if idx := nora.Get("/admin/products").Body; strings.Contains(idx, "Torque wrench") || !strings.Contains(idx, "Hex nut") {
				t.Error("vendor scope did not filter the index")
			}
			wantStatus(t, nora.Get("/admin/orders/ord_101"), http.StatusNotFound)
			wantStatus(t, nora.Get("/admin/orders/ord_100"), http.StatusOK)
			if strings.Contains(nora.Get("/admin/orders?per=25").Body, "buyer1@") {
				t.Error("partner scope did not filter orders")
			}
		})
	})
}

func TestCSRFOnMutations(t *testing.T) {
	backends(t, func(t *testing.T, e *env) {
		t.Helper()

		max := e.c.As("max")
		max.Get("/admin/products/1")
		wantStatus(t, max.PostRaw("/admin/products/1/delete", url.Values{"_csrf": {"forged"}}), http.StatusForbidden)
		wantStatus(t, max.PostRaw("/admin/products/1/actions/archive", url.Values{}), http.StatusForbidden)
		if e.scalar(`SELECT status FROM products WHERE id = 1`) != "active" {
			t.Fatal("mutation without a valid CSRF token wrote")
		}
		res := max.Post("/admin/products/2/actions/archive", nil)
		wantStatus(t, res, http.StatusSeeOther)
	})
}

func TestOptimisticLocking(t *testing.T) {
	backends(t, func(t *testing.T, e *env) {
		t.Helper()

		l := e.c.As("max").Live("/admin/products/1/edit")
		e.exec(`UPDATE products SET name = 'Theirs', updated_at = ? WHERE id = 1`, "2026-12-03 10:00:00+00:00")
		f := l.Push("form.save", map[string]any{"name": "Mine", "sku": "ANC-1", "status": "active", "category": "fasteners", "price_cents": "12.50", "stock": "120", "active": "true"})
		if !strings.Contains(f.Raw, "changed by someone else") {
			t.Fatalf("conflict: %.600s", f.Raw)
		}
		if got := e.scalar(`SELECT name FROM products WHERE id = 1`); got != "Theirs" {
			t.Fatalf("conflicting save overwrote the row: %q", got)
		}
		if e.audits("admin.product.update", "success") != 0 {
			t.Error("a refused save was audited as a success")
		}
	})
}

func TestAuditRollsBackInTheTransaction(t *testing.T) {
	backends(t, func(t *testing.T, e *env) {
		t.Helper()

		save := map[string]any{"name": "Anchor bolt v2", "sku": "ANC-1", "status": "active", "category": "fasteners", "price_cents": "12.50", "stock": "120", "active": "true"}
		e.exec(`ALTER TABLE fletch_audit_log RENAME TO fletch_audit_log_away`)
		l := e.c.As("max").Live("/admin/products/1/edit")
		f := l.Push("form.save", save)
		if f.Redirect != "" || !strings.Contains(f.Raw, "Could not save") {
			t.Fatalf("save with a failing audit: %.600s", f.Raw)
		}
		e.exec(`ALTER TABLE fletch_audit_log_away RENAME TO fletch_audit_log`)
		if got := e.scalar(`SELECT name FROM products WHERE id = 1`); got != "Anchor bolt" {
			t.Fatalf("audit failure did not roll the write back: %q", got)
		}

		l = e.c.As("max").Live("/admin/products/2/edit")
		f = l.Push("form.save", map[string]any{"name": "Hex nut", "sku": "ANC-1", "status": "active", "category": "fasteners", "price_cents": "0.35", "stock": "9000", "active": "true"})
		if f.Redirect != "" {
			t.Fatalf("duplicate SKU saved: %+v", f)
		}
		if e.scalar(`SELECT sku FROM products WHERE id = 2`) != "HEX-6" || e.audits("admin.product.update", "success") != 0 {
			t.Fatal("a failed write changed the row or left a success event")
		}

		l = e.c.As("max").Live("/admin/products/1/edit")
		if f := l.Push("form.save", save); f.Redirect == "" {
			t.Fatalf("save after restoring the audit table: %.600s", f.Raw)
		}
		if e.audits("admin.product.update", "success") != 1 {
			t.Fatal("successful save has no audit event")
		}
	})
}
