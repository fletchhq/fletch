package fletch

import (
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"fletch.page/assets"
	"fletch.page/live/client"
	"fletch.page/router"
)

func TestPublicFiles(t *testing.T) {
	files := fstest.MapFS{"icons/a.png": {Data: []byte("icon")}, "site.css": {Data: []byte("css")}, "icons/.secret": {}, ".hidden/a": {}, "pipe": {Mode: fs.ModeNamedPipe}}
	resolver := assets.NewFSResolver(files, assets.Manifest{Entries: map[string]assets.Asset{"site.css": {URL: "/assets/site.css"}}})
	app := New(
		WithPublicFile("/favicon.ico", files, "icons/a.png"),
		WithPublicFile("/assets/images/a.png", files, "icons/a.png"),
		WithPublicFS("/static/", files),
		WithAssets(resolver),
		WithRoutes(func(r *router.Router) {
			r.Use(func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("X-Test", "yes")
					next.ServeHTTP(w, r)
				})
			})
			r.Mount("/", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(418) }))
			r.Handle("GET", "/static/page", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
		}))
	for _, tc := range []struct {
		method, path, byteRange string
		code                    int
		body                    string
	}{
		{"GET", "/favicon.ico", "", 200, "icon"},
		{"HEAD", "/assets/images/a.png", "", 200, ""},
		{"GET", "/assets/images/a.png", "", 200, "icon"},
		{"GET", "/static/icons/a.png", "bytes=1-2", 206, "co"},
		{"HEAD", "/static/site.css", "", 200, ""},
		{"POST", "/static/site.css", "", 405, ""},
		{"GET", "/static/page", "", 204, ""},
		{"GET", "/staticx", "", 418, ""},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.Header.Set("Range", tc.byteRange)
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.code || rec.Header().Get("X-Test") != "yes" || tc.code != 405 && rec.Body.String() != tc.body {
			t.Errorf("%s %s: %d %q %v", tc.method, tc.path, rec.Code, rec.Body, rec.Header())
		}
		if tc.code == 405 && rec.Header().Get("Allow") != "GET, HEAD" {
			t.Errorf("Allow: %v", rec.Header())
		}
		if (tc.code == 200 || tc.code == 206) && rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("missing nosniff: %v", rec.Header())
		}
	}
	for _, p := range []string{
		"/static", "/static/", "/static/icons", "/static/icons/", "/static/missing", "/static/pipe",
		"/static/icons/.secret", "/static/%2ehidden/a",
		"/static/../site.css", "/static/%2e%2e/site.css", "/static//site.css",
		"/static/icons%2Fa.png", "/static%2ficons/a.png", "/static/icons%5ca.png",
		"/static/site.css%00", "/assets/images%2fa.png",
	} {
		if rec := getHost(app, "brand.test", p); rec.Code != 404 {
			t.Errorf("%s: %d %q", p, rec.Code, rec.Body)
		}
	}
	if rec := getHost(app, "brand.test", "/assets/site.css"); rec.Code != 200 || rec.Body.String() != "css" {
		t.Errorf("default assets: %d %q", rec.Code, rec.Body)
	}
	if rec := getHost(New(), "brand.test", "/favicon.ico"); rec.Code != 404 {
		t.Errorf("default favicon: %d", rec.Code)
	}
}

func TestAssetsHandler(t *testing.T) {
	resolver := cssResolver("/assets/site.css")
	app := New(WithAssets(resolver), WithAlpine(), WithAssetsHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != "brand.test" || r.URL.Path != "/assets/site.css" {
			http.NotFound(w, r)
			return
		}
		assetEcho(w, r)
	})))
	if rec := getHost(app, "brand.test", "/assets/site.css"); rec.Body.String() != "/assets/site.css /assets/site.css" || app.Assets() != resolver {
		t.Errorf("resolver: %q", rec.Body)
	}
	if rec := getHost(app, "other.test", "/assets/site.css"); rec.Code != 404 {
		t.Errorf("other host: %d", rec.Code)
	}
	for _, p := range append(app.alpine.Paths(), client.Path()) {
		if rec := getHost(app, "brand.test", p); rec.Code != 200 {
			t.Errorf("%s: %d", p, rec.Code)
		}
	}
}

type publicMetrics struct{ fakeObservability }

func (*publicMetrics) MetricsPath() string { return "/ops/stats" }

func TestPublicRejectsInvalidOptions(t *testing.T) {
	files := fstest.MapFS{}
	reject := func(name string, opts ...Option) {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Error("New accepted invalid options")
				}
			}()
			New(opts...)
		})
	}
	for _, p := range []string{"", "/", "a", "/static//", "/a/../b", "/a/.b", "/a/{id}", "/a/*", "/a/:id", "/a%2fb", "/a?b", "/a#b", "/a\\b", "/assets/", "/healthz/x", "/readyz", "/metrics/x", "/_fletch/x"} {
		reject("prefix "+p, WithPublicFS(p, files))
	}
	for _, name := range []string{"", ".", "a/", "../a", "a/.env", "/a", "a\\b", "a\x00b"} {
		reject("name "+name, WithPublicFile("/a", files, name))
	}
	reject("nil", WithPublicFS("/a", nil))
	reject("typed nil", WithPublicFile("/a", fstest.MapFS(nil), "a"))
	reject("nil handler", WithAssetsHandler(nil))
	reject("nil function", WithAssetsHandler(http.HandlerFunc(nil)))
	reject("duplicate handler", WithAssetsHandler(http.NotFoundHandler()), WithAssetsHandler(http.NotFoundHandler()))
	reject("duplicate alias", WithPublicFile("/a", files, "a"), WithPublicFile("/a", files, "b"))
	reject("overlap", WithPublicFile("/a/b", files, "a"), WithPublicFS("/a", files))
	reject("metrics", WithPublicFile("/ops/stats/log", files, "a"), WithObservability(&publicMetrics{}))
	reject("metrics parent", WithObservability(&publicMetrics{}), WithPublicFS("/ops", files))
	reject("existing mount", WithRoutes(func(r *router.Router) { r.Mount("/a/b", http.NotFoundHandler()) }), WithPublicFS("/a", files))
	reject("existing alias", WithRoutes(func(r *router.Router) { r.Handle("HEAD", "/a", http.NotFoundHandler()) }), WithPublicFile("/a", files, "a"))
	reject("assets mount", WithRoutes(func(r *router.Router) { r.Mount("/assets/", http.NotFoundHandler()) }), WithAssetsHandler(http.NotFoundHandler()))
}

func TestPublicAdminMount(t *testing.T) {
	app := New(WithPublicFS("/docs/files", fstest.MapFS{"a": {Data: []byte("ok")}}), WithPublicFile("/icon", fstest.MapFS{}, "a"))
	err := MountAdmin(app, &fakePanel{path: "/docs"}, &fakePanel{path: "/icon/edit"}, &fakePanel{path: "/other"})
	if err == nil || !strings.Contains(err.Error(), "/docs") || !strings.Contains(err.Error(), "/icon/edit") || len(app.adminPanels) != 0 {
		t.Fatalf("joined errors: %v", err)
	}
	root := &rootPanel{fakePanel: fakePanel{path: "/"}, prefixes: []string{"/", "/docs/files/edit", "/icon"}}
	if err := MountAdminHost(app, "admin.test", root); err == nil || !strings.Contains(err.Error(), "/docs/files/edit") || !strings.Contains(err.Error(), "/icon") {
		t.Fatalf("root errors: %v", err)
	}
	root.prefixes = []string{"/", "/docs/files2"}
	if err := MountAdminHost(app, "admin.test", root); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for _, host := range []string{"admin.test", "brand.test"} {
				if rec := getHost(app, host, "/docs/files/a"); rec.Body.String() != "ok" {
					t.Errorf("%s file: %d %q", host, rec.Code, rec.Body)
				}
				if rec := getHost(app, host, "/docs/files2"); (rec.Code == 200) != (host == "admin.test") {
					t.Errorf("%s panel: %d", host, rec.Code)
				}
			}
		})
	}
	wg.Wait()
}
