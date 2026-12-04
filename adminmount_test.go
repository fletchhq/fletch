package fletch

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

type fakePanel struct {
	path    string
	err     error
	adopted AdminHost
}

func (p *fakePanel) Path() string { return p.path }
func (p *fakePanel) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("panel " + p.path + " " + r.URL.Path))
	})
}
func (p *fakePanel) Adopt(h AdminHost) error { p.adopted = h; return p.err }

func TestMountAdminServesPanelsAndHandsThemTheApp(t *testing.T) {
	app := New()
	a, b := &fakePanel{path: "/admin"}, &fakePanel{path: "/partners"}
	if err := MountAdmin(app, a, b); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, want string }{
		{"/admin", "panel /admin"},
		{"/admin/orders/7", "panel /admin"},
		{"/partners/", "panel /partners"},
	} {
		rec := get(app, c.path)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), c.want) {
			t.Errorf("GET %s = %d %q, want %q", c.path, rec.Code, rec.Body.String(), c.want)
		}
	}
	if a.adopted == nil || a.adopted.Authenticator() != app.Auth() {
		t.Fatal("panel did not adopt the app's authenticator")
	}
	bundle := a.adopted.AlpineBundle()
	if bundle == nil || b.adopted.AlpineBundle() != bundle {
		t.Fatal("panels did not share one Alpine bundle")
	}
	for _, p := range bundle.Paths() {
		if code := get(app, p).Code; code != http.StatusOK {
			t.Errorf("GET %s = %d; the admin Alpine bundle is not served", p, code)
		}
	}
}

func TestMountAdminUsesTheAppsAlpineBundle(t *testing.T) {
	app := New(WithAlpine())
	p := &fakePanel{path: "/admin"}
	if err := MountAdmin(app, p); err != nil {
		t.Fatal(err)
	}
	if p.adopted.AlpineBundle() != app.Alpine() {
		t.Error("panel did not get the app's Alpine bundle")
	}
}

func TestMountAdminReportsEveryErrorAndMountsNothing(t *testing.T) {
	app := New()
	bad := &fakePanel{path: "/admin", err: errors.New("admin: panel \"admin\": WithPolicy is required")}
	dup := &fakePanel{path: "/admin"}
	err := MountAdmin(app, bad, dup, nil)
	if err == nil {
		t.Fatal("MountAdmin accepted a misconfigured panel")
	}
	for _, want := range []string{"WithPolicy is required", "two panels at /admin", "nil panel"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if code := get(app, "/admin").Code; code != http.StatusNotFound {
		t.Errorf("GET /admin = %d after a failed MountAdmin, want 404", code)
	}
}

// livePanel is a panel whose page is a Live handler that binds sessions to
// the X-Session header.
type livePanel struct {
	fakePanel
	h *live.Handler
}

type staticView struct{}

var staticTpl = slot.Template{Fingerprint: slot.Fingerprint([]string{"<p>panel</p>"}, nil, nil), Statics: []string{"<p>panel</p>"}}

func (staticView) Mount(*live.Ctx) error                 { return nil }
func (staticView) RenderSlots(*slot.Track) slot.Rendered { return slot.Rendered{Template: staticTpl} }

func (p *livePanel) Handler() http.Handler         { return p.h }
func (p *livePanel) LiveHandlers() []*live.Handler { return []*live.Handler{p.h} }

func TestMountAdminJoinsPanelLiveSessionsToTheApp(t *testing.T) {
	app := New()
	p := &livePanel{fakePanel: fakePanel{path: "/admin"}, h: live.New(func() live.Component { return staticView{} },
		live.WithSessionBinding(func(r *http.Request) string { return r.Header.Get("X-Session") }))}
	if err := MountAdmin(app, p); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("X-Session", "s1")
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "data-f-live") {
		t.Fatalf("GET /admin = %d\n%s", rec.Code, rec.Body.String())
	}
	if n := app.EvictLiveBinding("s1"); n != 1 {
		t.Fatalf("EvictLiveBinding(s1) = %d, want 1: the panel's Live sessions are not the app's", n)
	}
}
