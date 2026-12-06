package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func probeReq(method, target string, info ExportInfo) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	return r.WithContext(WithExport(r.Context(), info))
}

func TestProbeRunsMiddlewareSkipsHandler(t *testing.T) {
	var ran []string
	mw := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ran = append(ran, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	handled := 0
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handled++ })
	rt := New()
	rt.Use(mw("outer"))
	g := rt.Group("/app", mw("group"))
	g.Handle(http.MethodPost, "/form", h)
	rt.Mount("/files", h)
	bare := New()
	bare.Handle(http.MethodPost, "/x", h)

	cases := []struct {
		name string
		h    http.Handler
		path string
		want []string
	}{
		{"group route", rt, "/app/form", []string{"outer", "group"}},
		{"mount", rt, "/files/a", []string{"outer"}},
		{"no middleware", bare, "/x", nil},
	}
	for _, tc := range cases {
		ran, handled = nil, 0
		rec := httptest.NewRecorder()
		tc.h.ServeHTTP(rec, probeReq(http.MethodPost, tc.path, ExportInfo{Probe: true}))
		if rec.Code != http.StatusNoContent || rec.Header().Get(ProbeHeader) != "reached" || handled != 0 {
			t.Errorf("%s: code %d probe %q handled %d", tc.name, rec.Code, rec.Header().Get(ProbeHeader), handled)
		}
		if len(ran) != len(tc.want) || len(ran) > 0 && ran[len(ran)-1] != tc.want[len(tc.want)-1] {
			t.Errorf("%s: middleware ran %v, want %v", tc.name, ran, tc.want)
		}
	}

	ran, handled = nil, 0
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, probeReq(http.MethodPost, "/app/form", ExportInfo{SiteOrigin: "https://example.com"}))
	if handled != 1 || rec.Header().Get(ProbeHeader) != "" {
		t.Fatalf("a non-probe export request must reach the handler: handled %d", handled)
	}
}

func TestProbeStoppedByMiddleware(t *testing.T) {
	rt := New()
	rt.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "csrf", http.StatusForbidden)
		})
	})
	rt.Handle(http.MethodPost, "/form", echo("x"))
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, probeReq(http.MethodPost, "/form", ExportInfo{Probe: true}))
	if rec.Code != http.StatusForbidden || rec.Header().Get(ProbeHeader) != "" {
		t.Fatalf("rejected probe = %d %q", rec.Code, rec.Header().Get(ProbeHeader))
	}
}

func TestExportFrom(t *testing.T) {
	if _, ok := ExportFrom(context.Background()); ok {
		t.Fatal("empty context reports an export")
	}
	info := ExportInfo{SiteOrigin: "https://example.com", LiveBase: "/_fletch/live", Credentials: true}
	got, ok := ExportFrom(WithExport(context.Background(), info))
	if !ok || got != info {
		t.Fatalf("ExportFrom = %+v %v", got, ok)
	}
}

func TestAliasSharesHandlerAndMiddleware(t *testing.T) {
	rt := New()
	g := rt.Group("/admin", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Auth") == "" {
				http.Error(w, "no", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	})
	g.Handle(http.MethodGet, "/live/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("page " + r.PathValue("id")))
	}), WithName("admin.live"), WithKind("live"))
	rt.Alias(http.MethodGet, "/admin/live/{id}", "/_fletch/live/admin/live/{id}", WithName("admin.live.live"), WithKind("live-endpoint"))

	if rec := do(rt, http.MethodGet, "/_fletch/live/admin/live/7"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("alias skipped the group middleware: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "/_fletch/live/admin/live/7", nil)
	req.Header.Set("Auth", "x")
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	if rec.Body.String() != "page 7" {
		t.Fatalf("alias body = %q", rec.Body.String())
	}
	var found bool
	for _, r := range rt.RouteTable() {
		if r.Name == "admin.live.live" {
			found = r.Kind == "live-endpoint" && r.Path == "/_fletch/live/admin/live/{id}" && len(r.Middleware) == 1
		}
	}
	if !found {
		t.Fatalf("alias missing from RouteTable: %+v", rt.RouteTable())
	}
	if h, ok := rt.RouteHandler(http.MethodGet, "/admin/live/{id}"); !ok || h == nil {
		t.Fatal("RouteHandler did not find the route")
	}
	if _, ok := rt.RouteHandler(http.MethodGet, "/nope"); ok {
		t.Fatal("RouteHandler found a missing route")
	}
	defer func() {
		if recover() == nil {
			t.Fatal("Alias of a missing route must panic")
		}
	}()
	New().Alias(http.MethodGet, "/nope", "/x")
}
