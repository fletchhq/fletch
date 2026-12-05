package admin_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
)

// impWorld is a world signed in through a real SessionCookie, with test
// routes to log in and to start an impersonation.
type impWorld struct {
	*world
	c       *admintest.Client
	impRec  *audit.MemoryRecorder
	prefix  string
	exitURL string
}

func newImpWorld(t *testing.T, path string, opts ...admin.PanelOption) *impWorld {
	t.Helper()
	cookie, err := auth.NewSessionCookie(auth.MemorySessions(), []byte(csrfSecret), auth.WithSecure(false))
	if err != nil {
		t.Fatal(err)
	}
	impRec := &audit.MemoryRecorder{}
	staff := func(_ context.Context, actor, _ string) error {
		if actor != "ada" {
			return auth.ErrForbidden
		}
		return nil
	}
	im, err := auth.NewImpersonation(cookie, staff, admin.ImpersonationAudit(impRec))
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, append([]admin.PanelOption{admin.WithPath(path), admin.WithAuth(cookie), admin.WithImpersonation(im)}, opts...)...)
	mux := http.NewServeMux()
	for _, rt := range w.panel.Routes() {
		mux.Handle(rt.Prefix, rt.Handler)
	}
	mux.HandleFunc("GET /test/login", func(rw http.ResponseWriter, r *http.Request) {
		if err := cookie.Login(rw, r, r.URL.Query().Get("user"), nil); err != nil {
			http.Error(rw, err.Error(), http.StatusInternalServerError)
		}
	})
	mux.HandleFunc("POST /test/impersonate", func(rw http.ResponseWriter, r *http.Request) {
		if err := im.Start(rw, r, r.URL.Query().Get("target"), "ticket 7"); err != nil {
			http.Error(rw, err.Error(), http.StatusForbidden)
		}
	})
	prefix := strings.TrimSuffix(path, "/")
	return &impWorld{world: w, c: admintest.New(t, mux), impRec: impRec, prefix: prefix, exitURL: prefix + "/_impersonation/exit"}
}

func (w *impWorld) home() string {
	if w.prefix == "" {
		return "/"
	}
	return w.prefix
}

func (w *impWorld) impersonate(target string) {
	w.t.Helper()
	res := w.c.PostRaw("/test/impersonate?target="+target, nil)
	wantStatus(w.t, res.Status, http.StatusOK, res.Body)
}

func TestImpersonationBannerAndExit(t *testing.T) {
	for _, path := range []string{"/admin", "/"} {
		t.Run(path, func(t *testing.T) {
			w := newImpWorld(t, path)
			if got := w.panel.ImpersonationExitPath(); got != w.exitURL {
				t.Fatalf("ImpersonationExitPath = %q, want %q", got, w.exitURL)
			}
			if path == "/" && !slices.Contains(w.panel.MountPrefixes(), "/_impersonation") {
				t.Fatalf("root panel does not claim /_impersonation: %v", w.panel.MountPrefixes())
			}
			w.c.Get("/test/login?user=ada")
			res := w.c.Get(w.home())
			wantStatus(t, res.Status, http.StatusOK, res.Body)
			if strings.Contains(res.Body, `class="impersonation"`) {
				t.Fatal("banner shown without an impersonation")
			}

			w.impersonate("otto")
			res = w.c.Get(w.home())
			wantStatus(t, res.Status, http.StatusOK, res.Body)
			noDoubleSlash(t, "impersonated home", res.Body)
			for _, want := range []string{`class="impersonation"`, `<strong>otto</strong>`, `<strong>ada</strong>`, `action="` + w.exitURL + `"`, `name="_csrf" value="` + w.c.CSRFToken(w.home())} {
				if !strings.Contains(res.Body, want) {
					t.Errorf("impersonated page lacks %s", want)
				}
			}

			res = w.c.PostRaw(w.exitURL, url.Values{"_csrf": {"forged"}})
			wantStatus(t, res.Status, http.StatusForbidden, res.Body)
			if res := w.c.Get(w.home()); !strings.Contains(res.Body, `class="impersonation"`) {
				t.Fatal("a forged exit ended the impersonation")
			}
			if res := w.c.Get(w.exitURL); res.Status != http.StatusMethodNotAllowed {
				t.Fatalf("GET exit = %d", res.Status)
			}

			res = w.c.Post(w.exitURL, nil)
			wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
			if loc := res.Header.Get("Location"); loc != w.panel.Path() {
				t.Fatalf("exit redirects to %q, want %q", loc, w.panel.Path())
			}
			res = w.c.Get(w.home())
			wantStatus(t, res.Status, http.StatusOK, res.Body)
			if strings.Contains(res.Body, `class="impersonation"`) || !strings.Contains(res.Body, "Ada Lovelace") {
				t.Fatal("after exit the page is not Ada's own")
			}

			evs := w.impRec.Events()
			if len(evs) != 2 || evs[0].Action != auth.ImpersonationStart || evs[1].Action != auth.ImpersonationStop {
				t.Fatalf("impersonation audit = %+v", evs)
			}
			for _, ev := range evs {
				if ev.Actor != "ada" || ev.Resource != "user/otto" || ev.Outcome != audit.Success {
					t.Errorf("impersonation event = %+v", ev)
				}
			}
			if evs[0].Metadata["reason"] != "ticket 7" {
				t.Errorf("start reason = %v", evs[0].Metadata)
			}
		})
	}
}

func TestImpersonatedMutationsRecordImpersonator(t *testing.T) {
	w := newImpWorld(t, "/admin")
	w.c.Get("/test/login?user=ada")
	w.impersonate("otto")

	res := w.c.Post("/admin/widgets/1/delete", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	res = w.c.Post("/admin/orders/ord_100/actions/refund", url.Values{"reason": {"damaged"}})
	if res.Status >= 500 {
		t.Fatalf("refund: %d %s", res.Status, res.Body)
	}

	var checked int
	for _, ev := range append(w.store.Events(), w.rec.Events()...) {
		if !strings.HasPrefix(ev.Action, "admin.") {
			continue
		}
		checked++
		if ev.Actor != "otto" || ev.Metadata["impersonator_id"] != "ada" {
			t.Errorf("%s: actor %q impersonator_id %v; want otto and ada", ev.Action, ev.Actor, ev.Metadata["impersonator_id"])
		}
	}
	if !hasEvent(w.store.Events(), "admin.widget.delete", audit.Success) || checked == 0 {
		t.Fatalf("delete not audited: %+v", w.store.Events())
	}

	w.c.Post("/admin/_impersonation/exit", nil)
	before := len(w.store.Events())
	res = w.c.Post("/admin/widgets/1/delete", nil)
	if res.Status >= 500 {
		t.Fatalf("second delete: %d", res.Status)
	}
	for _, ev := range w.store.Events()[before:] {
		if _, ok := ev.Metadata["impersonator_id"]; ok || ev.Actor != "ada" {
			t.Errorf("event after exit = %+v", ev)
		}
	}
}

func TestImpersonatedUserWithoutAccessCanExit(t *testing.T) {
	w := newImpWorld(t, "/admin")
	w.c.Get("/test/login?user=ada")
	w.impersonate("oscar")

	res := w.c.Get("/admin")
	wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	if !strings.Contains(res.Body, `action="/admin/_impersonation/exit"`) || !strings.Contains(res.Body, "<strong>oscar</strong>") {
		t.Fatalf("forbidden page has no exit: %s", res.Body)
	}
	if strings.Contains(res.Body, `href="/admin/orders"`) {
		t.Fatal("forbidden page shows panel navigation")
	}
	denied := slices.IndexFunc(w.rec.Events(), func(e audit.Event) bool { return e.Action == "admin.access" && e.Outcome == audit.Denied })
	if denied < 0 || w.rec.Events()[denied].Actor != "oscar" || w.rec.Events()[denied].Metadata["impersonator_id"] != "ada" {
		t.Fatalf("denied access audit = %+v", w.rec.Events())
	}

	_, rest, ok := strings.Cut(res.Body, `name="_csrf" value="`)
	token, _, _ := strings.Cut(rest, `"`)
	if !ok || token == "" {
		t.Fatalf("forbidden page has no CSRF token: %s", res.Body)
	}
	res = w.c.PostRaw("/admin/_impersonation/exit", url.Values{"_csrf": {token}})
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	res = w.c.Get("/admin")
	wantStatus(t, res.Status, http.StatusOK, res.Body)
	if strings.Contains(res.Body, `class="impersonation"`) || !strings.Contains(res.Body, "Ada Lovelace") {
		t.Fatal("after exit the page is not Ada's own")
	}
}

func TestImpersonationExitWithoutImpersonation(t *testing.T) {
	w := newImpWorld(t, "/admin")
	w.c.Get("/test/login?user=ada")
	res := w.c.Post("/admin/_impersonation/exit", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if len(w.impRec.Events()) != 0 {
		t.Fatalf("exit without an impersonation was recorded: %+v", w.impRec.Events())
	}

	w.c.Get("/test/login?user=otto")
	if res := w.c.PostRaw("/test/impersonate?target=vera", nil); res.Status != http.StatusForbidden {
		t.Fatalf("otto may not impersonate: %d", res.Status)
	}
	if evs := w.impRec.Events(); len(evs) != 1 || evs[0].Action != auth.ImpersonationDenied || evs[0].Outcome != audit.Denied || evs[0].Actor != "otto" {
		t.Fatalf("denial audit = %+v", evs)
	}

	plain := newWorld(t)
	if plain.panel.ImpersonationExitPath() != "" {
		t.Fatal("exit path without WithImpersonation")
	}
	if res := plain.c.As("ada").Post("/admin/_impersonation/exit", nil); res.Status != http.StatusNotFound {
		t.Fatalf("exit served without WithImpersonation: %d", res.Status)
	}
}

// With the app's own CSRF token and no panel middleware, the exit checks
// the token itself.
func TestImpersonationExitChecksAppCSRFToken(t *testing.T) {
	w := newImpWorld(t, "/admin", admin.WithCSRFSecret(nil), admin.WithCSRFToken(func(*http.Request) string { return "app-token" }))
	w.c.Get("/test/login?user=ada")
	w.impersonate("otto")
	for _, form := range []url.Values{{"_csrf": {"forged"}}, {}} {
		res := w.c.PostRaw(w.exitURL, form)
		wantStatus(t, res.Status, http.StatusForbidden, res.Body)
	}
	if res := w.c.Get(w.home()); !strings.Contains(res.Body, `value="app-token"`) {
		t.Fatal("banner does not carry the app's CSRF token")
	}
	res := w.c.PostRaw(w.exitURL, url.Values{"_csrf": {"app-token"}})
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if res := w.c.Get(w.home()); strings.Contains(res.Body, `class="impersonation"`) {
		t.Fatal("still impersonating after exit")
	}
}
