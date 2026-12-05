package fletch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func getHost(app *App, host, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, req)
	return rec
}

func TestMountAdminHostServesPanelsOnlyOnItsHost(t *testing.T) {
	app := New()
	app.Router().Host("brand-a.com").Handle(http.MethodGet, "/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("brand a"))
	}))
	p := &fakePanel{path: "/admin"}
	if err := MountAdminHost(app, "admin.platform.com", p); err != nil {
		t.Fatal(err)
	}
	if p.adopted == nil || p.adopted.Authenticator() != app.Auth() {
		t.Fatal("panel did not adopt the app")
	}
	for _, host := range []string{"admin.platform.com", "ADMIN.platform.com:8443"} {
		rec := getHost(app, host, "/admin/orders")
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Body.String(), "panel /admin") {
			t.Errorf("GET %s/admin/orders = %d %q, want the panel", host, rec.Code, rec.Body.String())
		}
	}
	for _, host := range []string{"brand-a.com", "example.com", ""} {
		if rec := getHost(app, host, "/admin"); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s/admin = %d %q, want 404", host, rec.Code, rec.Body.String())
		}
	}
	for _, path := range p.adopted.AlpineBundle().Paths() {
		if code := getHost(app, "admin.platform.com", path).Code; code != http.StatusOK {
			t.Errorf("GET admin.platform.com%s = %d; the Alpine bundle does not reach the admin host", path, code)
		}
	}
	if len(app.adminPanels) != 1 {
		t.Errorf("adminPanels = %d, want 1 for inspect", len(app.adminPanels))
	}
}

func TestMountAdminHostRejectsBadInput(t *testing.T) {
	app := New()
	if err := MountAdminHost(app, "not a host", &fakePanel{path: "/admin"}); err == nil ||
		!strings.Contains(err.Error(), "fletch: MountAdminHost:") {
		t.Errorf("invalid host: err = %v", err)
	}
	err := MountAdminHost(app, "admin.platform.com", &fakePanel{path: "/admin"}, &fakePanel{path: "/admin"}, nil)
	if err == nil {
		t.Fatal("MountAdminHost accepted duplicate and nil panels")
	}
	for _, want := range []string{"MountAdminHost: two panels at /admin", "MountAdminHost: nil panel"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if rec := getHost(app, "admin.platform.com", "/admin"); rec.Code != http.StatusNotFound {
		t.Errorf("a failed MountAdminHost mounted a panel: %d", rec.Code)
	}
}
