package fletch

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/live/client"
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

type rootPanel struct {
	fakePanel
	prefixes []string
}

func (p *rootPanel) MountPrefixes() []string { return p.prefixes }

func TestMountAdminHostServesRootPanelBesideInfraRoutes(t *testing.T) {
	app := New()
	app.Router().Handle(http.MethodGet, "/login", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("login"))
	}))
	p := &rootPanel{fakePanel: fakePanel{path: "/"}, prefixes: []string{"/", "/_assets", "/_search", "/_upload", "/pages", "/orders"}}
	if err := MountAdminHost(app, "admin.platform.com", p); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/"}, {http.MethodHead, "/"}, {http.MethodPost, "/"},
		{http.MethodGet, "/orders"}, {http.MethodGet, "/orders/7/edit"}, {http.MethodPost, "/orders/7/delete"},
		{http.MethodGet, "/_assets/admin.css"}, {http.MethodPost, "/_search"}, {http.MethodGet, "/pages/reports"},
	} {
		req := httptest.NewRequest(c.method, c.path, nil)
		req.Host = "admin.platform.com"
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || (c.method != http.MethodHead && rec.Body.String() != "panel / "+c.path) {
			t.Errorf("%s admin.platform.com%s = %d %q, want the panel", c.method, c.path, rec.Code, rec.Body.String())
		}
	}
	for path, want := range map[string]string{"/healthz": "", "/readyz": "", "/login": "login", "/_fletch/x": "", "/ordersx": "", "/assets/site.css": ""} {
		rec := getHost(app, "admin.platform.com", path)
		if strings.HasPrefix(rec.Body.String(), "panel ") {
			t.Errorf("GET admin.platform.com%s reached the root panel", path)
		}
		if want != "" && rec.Body.String() != want {
			t.Errorf("GET admin.platform.com%s = %q, want the app's %q", path, rec.Body.String(), want)
		}
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		if code := getHost(app, "admin.platform.com", path).Code; code != http.StatusOK {
			t.Errorf("GET admin.platform.com%s = %d", path, code)
		}
	}
	for _, path := range append(p.adopted.AlpineBundle().Paths(), client.Path()) {
		if code := getHost(app, "admin.platform.com", path).Code; code != http.StatusOK {
			t.Errorf("GET admin.platform.com%s = %d; a script the panel loads does not reach the admin host", path, code)
		}
	}
	if rec := getHost(app, "brand-a.com", "/"); strings.HasPrefix(rec.Body.String(), "panel ") {
		t.Error("the root panel answered on another host")
	}
}

func TestMountAdminRefusesRootAndInfraPaths(t *testing.T) {
	for _, c := range []struct {
		name   string
		hosted bool
		panel  AdminPanel
		want   string
	}{
		{"root on the shared router", false, &rootPanel{fakePanel: fakePanel{path: "/"}, prefixes: []string{"/"}}, "MountAdmin: a panel at / would cover the app's routes; serve it on its own host with MountAdminHost"},
		{"healthz", false, &fakePanel{path: "/healthz"}, "panel path /healthz collides with the app's infrastructure routes"},
		{"under _fletch", true, &fakePanel{path: "/_fletch/admin"}, "panel path /_fletch/admin collides"},
		{"root without prefixes", true, &fakePanel{path: "/"}, "a panel at / must list its MountPrefixes"},
		{"root resource on readyz", true, &rootPanel{fakePanel: fakePanel{path: "/"}, prefixes: []string{"/", "/readyz"}}, "the root panel's /readyz collides with the app's infrastructure routes"},
		{"root resource on assets", true, &rootPanel{fakePanel: fakePanel{path: "/"}, prefixes: []string{"/", "/assets"}}, "the root panel's /assets collides"},
	} {
		app := New()
		var err error
		if c.hosted {
			err = MountAdminHost(app, "admin.platform.com", c.panel)
		} else {
			err = MountAdmin(app, c.panel)
		}
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
		if len(app.adminPanels) != 0 {
			t.Errorf("%s: a refused panel was mounted", c.name)
		}
	}

	app := New()
	err := MountAdminHost(app, "admin.platform.com",
		&rootPanel{fakePanel: fakePanel{path: "/"}, prefixes: []string{"/", "/ops"}}, &fakePanel{path: "/ops"})
	if err == nil || !strings.Contains(err.Error(), "the root panel's /ops collides with the panel at /ops") {
		t.Errorf("root panel over another panel: %v", err)
	}
	if err := MountAdminHost(app, "admin.platform.com", &fakePanel{path: "/admin"}); err != nil {
		t.Errorf("a panel below the root on a host: %v", err)
	}
}
