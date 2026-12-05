package shop_test

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/testkit"
)

// bioSubjects adds two partner-portal users, one per partner, to the back
// office subjects.
func bioSubjects() map[string]rbac.Subject {
	m := maps.Clone(subjects)
	m["pat"] = rbac.Subject{Roles: []string{"partner"}, Attrs: map[string]any{"partner": "north"}}
	m["sid"] = rbac.Subject{Roles: []string{"partner"}, Attrs: map[string]any{"partner": "south"}}
	return m
}

type bioEnv struct {
	*env
	queue quiver.Queue
}

// bioBackends runs fn on an app serving the back office at /admin and the
// partner portal at /partners, over SQLite and Postgres.
func bioBackends(t *testing.T, fn func(t *testing.T, e *bioEnv)) {
	t.Helper()

	t.Run("sqlite", func(t *testing.T) {
		db := sqlite.Memory(t)
		fn(t, newBioEnv(t, db, db.StdDB(), nock.SQLite))
	})
	t.Run("postgres", func(t *testing.T) {
		std := testkit.Postgres(t)
		fn(t, newBioEnv(t, nock.Wrap(std, nock.Postgres), std, nock.Postgres))
	})
}

func newBioEnv(t *testing.T, db shopDB, std *sql.DB, d nock.Dialect) *bioEnv {
	t.Helper()
	ctx := context.Background()
	if err := shop.Migrate(ctx, std, d); err != nil {
		t.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		t.Fatal(err)
	}
	q := quiver.New(quiver.NewMemoryDriver())
	shop.RegisterPayoutJobs(q, db)
	who := admin.WithSubject(admintest.Subjects(bioSubjects()))
	back, err := shop.NewPanel(std, d, who, admin.WithSubjectTTL(0))
	if err != nil {
		t.Fatal(err)
	}
	portal, err := shop.NewPartnerPanel(std, d, who, admin.WithSubjectTTL(0))
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte(csrfSecret))
	if err != nil {
		t.Fatal(err)
	}
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(admintest.Auth()), fletch.WithQuiver(q))
	app.Use(csrf)
	if err := fletch.MountAdmin(app, back, portal); err != nil {
		t.Fatal(err)
	}
	return &bioEnv{env: &env{t: t, db: db, sql: std, d: d, c: admintest.New(t, app.Handler())}, queue: q}
}

func bodyHas(t *testing.T, res *admintest.Response, path string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(res.Body, w) {
			t.Errorf("%s lacks %q", path, w)
		}
	}
}

func bodyLacks(t *testing.T, res *admintest.Response, path string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(res.Body, b) {
			t.Errorf("%s shows %q", path, b)
		}
	}
}

func TestBioTideScreens(t *testing.T) {
	bioBackends(t, func(t *testing.T, e *bioEnv) {
		t.Helper()

		olive, max, cleo := e.c.As("olive"), e.c.As("max"), e.c.As("cleo")
		for path, want := range map[string][]string{
			"/admin":                            {"Gross revenue", "Revenue", "Orders by status", "Recent orders", `role="img"`},
			"/admin/products":                   {"Anchor bolt"},
			"/admin/orders":                     {"10422"},
			"/admin/coa_lots":                   {"ANC-2611"},
			"/admin/partners":                   {"Northwind Clinic", "Sable Wellness Co."},
			"/admin/partners/north":             {"Upline Ursula Quill", "Premier"},
			"/admin/plans":                      {"Premier", "Standard"},
			"/admin/payout_runs":                {"pr-2026-11-1", "Paid"},
			"/admin/payout_runs/pr-2026-11-1":   {"$12,345.00", "$7,777.77"},
			"/admin/pages/commission-run":       {"New commission run", "2026-12"},
			"/admin/pages/settings":             {"Meridian Supply", "help@example.com", "Save settings"},
			"/admin/orders/ord_100/fulfillment": {"Fulfillment for #", "10400", "ShipBob", "Not started"},
		} {
			res := olive.Get(path)
			wantStatus(t, res, http.StatusOK)
			bodyHas(t, res, path, want...)
		}

		res := max.Get("/admin/partners/north")
		wantStatus(t, res, http.StatusOK)
		bodyLacks(t, res, "max /admin/partners/north", "Upline Ursula Quill")
		res = max.Get("/admin/plans/premier")
		wantStatus(t, res, http.StatusOK)
		bodyLacks(t, res, "max /admin/plans/premier", "1900")
		bodyHas(t, max.Get("/admin/orders/ord_100"), "max order", "/admin/orders/ord_100/fulfillment")

		wantStatus(t, cleo.Get("/admin/pages/commission-run"), http.StatusForbidden)
		wantStatus(t, cleo.Get("/admin/orders/ord_100/fulfillment"), http.StatusForbidden)
		bodyLacks(t, cleo.Get("/admin/orders/ord_100"), "cleo order", "/admin/orders/ord_100/fulfillment")
		res = cleo.Get("/admin/pages/settings")
		wantStatus(t, res, http.StatusOK)
		bodyLacks(t, res, "cleo settings", "Save settings")
		wantStatus(t, cleo.Get("/admin/partners"), http.StatusForbidden)
		wantStatus(t, e.c.As("pat").Get("/admin"), http.StatusForbidden)
	})
}

func TestVoidOrder(t *testing.T) {
	bioBackends(t, func(t *testing.T, e *bioEnv) {
		t.Helper()

		l := e.c.As("max").Live("/admin/orders/ord_100")
		run := openAction(t, l, map[string]any{"key": "void"})
		if f := runAction(l, run, map[string]any{}); f.Err != nil {
			t.Fatalf("void: %v", f.Err)
		}
		if got := e.scalar(`SELECT status FROM orders WHERE id = 'ord_100'`); got != "voided" {
			t.Fatalf("order after void = %q", got)
		}
		if e.audits("admin.order.void", "success") != 1 {
			t.Fatal("void was not audited")
		}
		shipped := e.c.As("max").Live("/admin/orders/ord_101")
		if f := shipped.Push("action.open", map[string]any{"key": "void"}); strings.Contains(f.Raw, "data-run") {
			t.Fatal("a shipped order offered the void dialog")
		}
		if got := e.scalar(`SELECT status FROM orders WHERE id = 'ord_101'`); got != "shipped" {
			t.Fatalf("shipped order became %q", got)
		}
	})
}

func TestFulfillmentRecordPage(t *testing.T) {
	bioBackends(t, func(t *testing.T, e *bioEnv) {
		t.Helper()

		max := e.c.As("max")
		l := max.Live("/admin/orders/ord_100/fulfillment")
		stale := max.Live("/admin/orders/ord_100/fulfillment")
		start := l.HandlerRef("submit", 0)
		if f := l.Submit(start, map[string]string{"provider": "Nowhere"}); f.Err != nil || !strings.Contains(f.Raw, "Pick a provider.") {
			t.Fatalf("an unknown provider was not refused: %+v", f)
		}
		if f := l.Submit(start, map[string]string{"provider": "ShipBob"}); f.Err != nil {
			t.Fatalf("start: %v", f.Err)
		}
		if msg := toastText(t, l); msg != "Sent #10400 to ShipBob" {
			t.Fatalf("toast = %q", msg)
		}
		if got := e.scalar(`SELECT provider || '|' || status FROM fulfillments WHERE order_id = 'ord_100'`); got != "ShipBob|submitted" {
			t.Fatalf("fulfillment = %q", got)
		}
		if e.audits("admin.order.fulfill", "success") != 1 {
			t.Fatal("the hand-off was not audited")
		}
		if f := stale.Submit(stale.HandlerRef("submit", 0), map[string]string{"provider": "Flexport"}); !strings.Contains(f.Raw, "already handed off") {
			t.Fatalf("a second hand-off from a stale page was not refused: %s", f.Raw)
		}
		if got := e.scalar(`SELECT count(*) FROM fulfillments WHERE order_id = 'ord_100'`); got != "1" {
			t.Fatalf("%s fulfillments after a second hand-off", got)
		}

		l = max.Live("/admin/orders/ord_100/fulfillment")
		if !strings.Contains(l.HTML, "Submitted with ShipBob") {
			t.Fatal("the page does not show the stage")
		}
		next := l.HandlerRef("click", 0)
		late := max.Live("/admin/orders/ord_100/fulfillment")
		for _, want := range []string{"packed", "shipped"} {
			if f := l.Click(next); f.Err != nil {
				t.Fatalf("advance: %v", f.Err)
			}
			if got := e.scalar(`SELECT status FROM fulfillments WHERE order_id = 'ord_100'`); got != want {
				t.Fatalf("stage = %q, want %q", got, want)
			}
		}
		if got := e.scalar(`SELECT status FROM orders WHERE id = 'ord_100'`); got != "shipped" {
			t.Fatalf("order after shipping = %q", got)
		}
		if f := late.Click(late.HandlerRef("click", 0)); !strings.Contains(f.Raw, "complete") {
			t.Fatalf("advancing a shipped fulfillment from a stale page was not refused: %s", f.Raw)
		}

		wantStatus(t, max.Get("/admin/orders/ord_999/fulfillment"), http.StatusNotFound)
		wantStatus(t, e.c.As("nora").Get("/admin/orders/ord_101/fulfillment"), http.StatusNotFound)
	})
}

// TestPayoutTwoPersonApproval is G3.3: the creator of a run cannot approve
// it through the UI, the service, or the database, and a second person
// can.
func TestPayoutTwoPersonApproval(t *testing.T) {
	bioBackends(t, func(t *testing.T, e *bioEnv) {
		t.Helper()

		max := e.c.As("max")
		l := max.Live("/admin/pages/commission-run")
		preview, create := l.HandlerRef("submit", 0), l.HandlerRef("submit", 1)
		f := l.Submit(preview, map[string]string{"period": "2026-12"})
		if f.Err != nil {
			t.Fatalf("preview: %v", f.Err)
		}
		for _, want := range []string{"Northwind Clinic", "$54.15", "W-9 missing"} {
			if !strings.Contains(f.Raw, want) {
				t.Errorf("preview lacks %q: %s", want, f.Raw)
			}
		}
		if e.scalar(`SELECT count(*) FROM payout_runs`) != "1" {
			t.Fatal("a preview created a run")
		}
		if f := l.Submit(create, map[string]string{"period": "1999-01"}); !strings.Contains(f.Raw, "Pick a period") {
			t.Fatalf("a period without orders was not refused: %s", f.Raw)
		}
		f = l.Submit(create, map[string]string{"period": "2026-12"})
		if f.Err != nil || f.Redirect != "/admin/payout_runs/pr-2026-12-1" {
			t.Fatalf("create: %+v", f)
		}
		if got := e.scalar(`SELECT status || '|' || total_cents || '|' || created_by || '|' || approved_by FROM payout_runs WHERE id = 'pr-2026-12-1'`); got != "pending_approval|5415|max|" {
			t.Fatalf("run = %q", got)
		}
		if got := e.scalar(`SELECT count(*) FROM payout_lines WHERE run_id = 'pr-2026-12-1'`); got != "1" {
			t.Fatalf("run has %s lines, want only the partner with a W-9", got)
		}

		ml := max.Live("/admin/payout_runs/pr-2026-12-1")
		if f := ml.Push("action.open", map[string]any{"key": "approve"}); strings.Contains(f.Raw, "data-run") {
			t.Fatal("the creator was offered the approval")
		}
		ctx := context.Background()
		for _, who := range []string{"max", "MAX"} {
			if err := (shop.Payouts{}).Approve(ctx, e.db, "pr-2026-12-1", who); !errors.Is(err, shop.ErrSamePerson) {
				t.Fatalf("the service let %s approve their own run: %v", who, err)
			}
		}
		if _, err := e.sql.Exec(e.q(`UPDATE payout_runs SET status = 'approved', approved_by = created_by WHERE id = ?`), "pr-2026-12-1"); err == nil {
			t.Fatal("the database let the creator approve their own run")
		}
		if got := e.scalar(`SELECT status FROM payout_runs WHERE id = 'pr-2026-12-1'`); got != "pending_approval" {
			t.Fatalf("run after the refused approvals = %q", got)
		}
		cleo := e.c.As("cleo")
		wantStatus(t, cleo.Get("/admin/payout_runs/pr-2026-12-1"), http.StatusForbidden)

		ol := e.c.As("olive").Live("/admin/payout_runs/pr-2026-12-1")
		run := openAction(t, ol, map[string]any{"key": "approve"})
		if f := runAction(ol, run, map[string]any{}); f.Err != nil {
			t.Fatalf("approve: %v", f.Err)
		}
		if got := e.scalar(`SELECT status || '|' || approved_by FROM payout_runs WHERE id = 'pr-2026-12-1'`); got != "approved|olive" {
			t.Fatalf("run after approval = %q", got)
		}
		if e.audits("admin.payout.approve", "success") != 1 || e.audits("admin.payout.create", "success") != 1 {
			t.Fatal("create and approve were not each audited once")
		}
		if n, err := e.queue.RunDue(ctx); err != nil || n != 1 {
			t.Fatalf("worker ran %d jobs: %v", n, err)
		}
		if got := e.scalar(`SELECT r.status || '|' || count(*) FROM payout_runs r JOIN payout_lines l ON l.run_id = r.id WHERE r.id = 'pr-2026-12-1' AND l.posted GROUP BY r.status`); got != "paid|1" {
			t.Fatalf("run after posting = %q", got)
		}
		if err := (shop.Payouts{}).Approve(ctx, e.db, "pr-2026-12-1", "olive"); !errors.Is(err, shop.ErrNotPending) {
			t.Fatalf("a paid run was approved again: %v", err)
		}
	})
}

func TestSettingsPage(t *testing.T) {
	bioBackends(t, func(t *testing.T, e *bioEnv) {
		t.Helper()

		l := e.c.As("max").Live("/admin/pages/settings")
		save := l.HandlerRef("submit", 0)
		f := l.Submit(save, map[string]string{"store_name": " ", "support_email": "nope <x@y>", "refund_window_days": "400"})
		for _, want := range []string{"Enter a name", "Enter an email address.", "0 to 365"} {
			if !strings.Contains(f.Raw, want) {
				t.Errorf("invalid settings lack %q: %s", want, f.Raw)
			}
		}
		if e.audits("admin.settings.update", "success") != 0 || e.scalar(`SELECT value FROM settings WHERE key = 'refund_window_days'`) != "30" {
			t.Fatal("invalid settings were saved")
		}
		f = l.Submit(save, map[string]string{"store_name": "BioTide", "support_email": "care@biotide.example", "refund_window_days": "30"})
		if f.Err != nil {
			t.Fatalf("save: %v", f.Err)
		}
		if got := e.scalar(`SELECT value FROM settings WHERE key = 'store_name'`) + "|" + e.scalar(`SELECT value FROM settings WHERE key = 'support_email'`); got != "BioTide|care@biotide.example" {
			t.Fatalf("settings = %q", got)
		}
		meta := e.scalar(`SELECT metadata FROM fletch_audit_log WHERE action = 'admin.settings.update'`)
		if !strings.Contains(meta, "store_name") || !strings.Contains(meta, "support_email") || strings.Contains(meta, "refund_window_days") {
			t.Fatalf("audit names the wrong settings: %s", meta)
		}

		cl := e.c.As("cleo").Live("/admin/pages/settings")
		f = cl.Submit(cl.HandlerRef("submit", 0), map[string]string{"store_name": "Hijacked", "support_email": "a@b.c", "refund_window_days": "1"})
		if f.Err == nil {
			t.Fatal("a clerk saved settings")
		}
		if got := e.scalar(`SELECT value FROM settings WHERE key = 'store_name'`); got != "BioTide" {
			t.Fatalf("store name after the clerk = %q", got)
		}
	})
}

// TestPartnerPortalLeaksNothing is G3.1: LeakScan crawls the partner
// portal as each partner, through index, detail, relations, search, the
// palette, and exports, and finds nothing of the other partner, no margin,
// and no upline. Revenue widgets are cached per subject, so each partner's
// dashboard shows only their own revenue.
func TestPartnerPortalLeaksNothing(t *testing.T) {
	bioBackends(t, func(t *testing.T, e *bioEnv) {
		t.Helper()

		southLine := e.scalar(`SELECT id FROM payout_lines WHERE partner_id = 'south'`)
		northLine := e.scalar(`SELECT id FROM payout_lines WHERE partner_id = 'north'`)
		common := []string{"9,876,54", "Upline Ursula Quill", "Upline Victor Ash", "rate_bp", "margin"}
		search := admintest.Searches("buyer", "Upline", "Sable", "Northwind", "ord_1", "Ursula")

		rep := admintest.LeakScan(t, e.c, "/partners", []string{"pat"},
			append([]string{"Sable Wellness Co.", "buyer1@example.com", "buyer3@example.com", "$7,777.77", "$275.77", "ord_101", "ord_103"}, common...),
			search, admintest.Probe("/partners/orders/ord_101", "/partners/partners/south", "/partners/payout_lines/"+southLine))
		if rep.Pages < 5 || rep.Searches == 0 {
			t.Errorf("the scan of pat reached too little: %+v", rep)
		}
		admintest.LeakScan(t, e.c, "/partners", []string{"sid"},
			append([]string{"Northwind Clinic", "buyer0@example.com", "buyer2@example.com", "$12,345.00", "$300.84", "ord_100", "ord_102"}, common...),
			search, admintest.Probe("/partners/orders/ord_100", "/partners/partners/north", "/partners/payout_lines/"+northLine))

		pat, sid := e.c.As("pat"), e.c.As("sid")
		for range 2 {
			patHome, sidHome := pat.Get("/partners"), sid.Get("/partners")
			bodyHas(t, patHome, "pat dashboard", "$300.84")
			bodyLacks(t, patHome, "pat dashboard", "$275.77")
			bodyHas(t, sidHome, "sid dashboard", "$275.77")
			bodyLacks(t, sidHome, "sid dashboard", "$300.84")
		}
		bodyHas(t, pat.Get("/partners/orders"), "pat orders", "10422")
		bodyHas(t, pat.Get("/partners/partners/north"), "pat profile", "Northwind Clinic", "$12,345.00")
		for _, p := range []string{"/partners/orders/ord_101", "/partners/partners/south", "/partners/payout_lines/" + southLine} {
			if res := pat.Get(p); res.Status != http.StatusNotFound && res.Status != http.StatusForbidden {
				t.Errorf("pat GET %s = %d", p, res.Status)
			}
		}
	})
}
