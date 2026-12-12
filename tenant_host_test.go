package fletch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"fletch.page/httpengine"
	"fletch.page/router"
)

func TestTenantHostFastServerParity(t *testing.T) {
	type key struct{}
	guard := router.TenantHosts(func(ctx context.Context, host string) (context.Context, bool, error) {
		return context.WithValue(ctx, key{}, host), true, nil
	}, "reserved.example")
	forwarded := router.WithForwarded([]string{"127.0.0.1"}, router.WithStrictForwardedHost())
	app := New(WithAllowMemoryQueue(), WithRouterOptions(forwarded), WithRoutes(func(rt *router.Router) {
		router.GetText(rt.Host("app.example"), "", "/", func(*router.Ctx, *fastNoInput) (string, error) { return "platform", nil })
		for _, pattern := range []string{"*", "{site}.example"} {
			rt.Host(pattern, guard).Handle("GET", "/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, pattern+" "+r.Context().Value(key{}).(string)+" "+r.Host)
			}))
		}
	}))
	if err := MountAdminHost(app, "admin.example", &fakePanel{path: "/admin"}); err != nil {
		t.Fatal(err)
	}
	hosts := app.Inspect().Hosts
	if hosts == nil || len(hosts.Groups) != 4 || hosts.Groups[2].Pattern != "{site}.example" || hosts.Groups[3].Pattern != "*" {
		t.Fatalf("hosts: %+v", hosts)
	}
	if f := hosts.Forwarded; !f.Enabled || !f.Host || f.Proto || len(f.Trusted) != 1 || f.Trusted[0] != "127.0.0.1" {
		t.Fatalf("hosts: %+v", hosts)
	}
	handler := app.Handler()
	srv := httpengine.New(httpengine.WithHandler(handler), httpengine.WithFastHandler(httpengine.FastHandlerFunc(app.ServeFast)))
	ln, err := httpengine.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Shutdown(t.Context()) }()
	client := http.Client{Timeout: 5 * time.Second}
	for _, tc := range []struct {
		path    string
		headers []string
		status  int
		body    string
	}{
		{"/", nil, 200, "platform"},
		{"/", []string{"Store.Example.:8443"}, 200, "{site}.example store.example Store.Example.:8443"},
		{"/", []string{"Brand.test"}, 200, "* brand.test Brand.test"},
		{"/", []string{"reserved.example"}, 404, ""},
		{"/", []string{"app.example:0"}, 400, ""},
		{"/", []string{"brand.test", "app.example"}, 400, ""},
		{"/admin", []string{"admin.example"}, 200, "panel /admin /admin"},
		{"/admin", []string{"brand.test"}, 404, ""},
		{"/admin", []string{"brand.test, admin.example"}, 400, ""},
	} {
		req, err := http.NewRequestWithContext(t.Context(), "GET", "http://"+ln.Addr().String()+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = "app.example"
		for _, h := range tc.headers {
			req.Header.Add("X-Forwarded-Host", h)
		}
		direct := req.Clone(t.Context())
		direct.RemoteAddr = "127.0.0.1:1234"
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, direct)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != tc.status || rec.Code != tc.status || string(body) != rec.Body.String() || (tc.status == 200 && string(body) != tc.body) {
			t.Errorf("%s %q: engine %d %q, handler %d %q, want %d %q", tc.path, tc.headers, res.StatusCode, body, rec.Code, rec.Body.String(), tc.status, tc.body)
		}
	}
}
