package cors

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func run(cfg Config, method, origin string, hdr map[string]string) (*httptest.ResponseRecorder, bool) {
	called := false
	h := New(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(200) }))
	req := httptest.NewRequest(method, "/api", nil)
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, called
}

func preflight(cfg Config, origin, method, headers string) (*httptest.ResponseRecorder, bool) {
	hdr := map[string]string{"Access-Control-Request-Method": method}
	if headers != "" {
		hdr["Access-Control-Request-Headers"] = headers
	}
	return run(cfg, "OPTIONS", origin, hdr)
}

func TestSimpleRequest(t *testing.T) {
	cfg := Config{AllowedOrigins: []string{"https://app.example.com"}, ExposedHeaders: []string{"X-Total"}, AllowCredentials: true}
	rec, called := run(cfg, "GET", "https://app.example.com", nil)
	h := rec.Header()
	if !called || h.Get("Access-Control-Allow-Origin") != "https://app.example.com" || h.Get("Access-Control-Allow-Credentials") != "true" || h.Get("Access-Control-Expose-Headers") != "X-Total" || h.Get("Vary") != "Origin" {
		t.Fatalf("%v", h)
	}
	rec, called = run(cfg, "GET", "https://evil.example", nil)
	if !called || rec.Header().Get("Access-Control-Allow-Origin") != "" || rec.Header().Get("Vary") != "Origin" {
		t.Fatalf("disallowed origin: %v", rec.Header())
	}
	rec, called = run(cfg, "GET", "", nil)
	if !called || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("no Origin: %v", rec.Header())
	}
}

func TestPreflight(t *testing.T) {
	cfg := Config{
		AllowedOrigins: []string{"https://app.example.com"}, AllowedMethods: []string{"GET", "PUT"},
		AllowedHeaders: []string{"Content-Type", "X-Token"}, MaxAge: 10 * time.Minute, AllowCredentials: true,
	}
	rec, called := preflight(cfg, "https://app.example.com", "PUT", "content-type, X-Token")
	h := rec.Header()
	if called || rec.Code != 204 || h.Get("Access-Control-Allow-Origin") != "https://app.example.com" ||
		h.Get("Access-Control-Allow-Methods") != "GET, PUT" || h.Get("Access-Control-Allow-Headers") != "content-type, X-Token" ||
		h.Get("Access-Control-Max-Age") != "600" || h.Get("Access-Control-Allow-Credentials") != "true" {
		t.Fatalf("%d %v called=%v", rec.Code, h, called)
	}
	for name, got := range map[string]*httptest.ResponseRecorder{
		"origin": first(preflight(cfg, "https://evil.example", "PUT", "")),
		"method": first(preflight(cfg, "https://app.example.com", "DELETE", "")),
		"header": first(preflight(cfg, "https://app.example.com", "PUT", "X-Other")),
	} {
		if got.Code != 403 || got.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s: %d %v", name, got.Code, got.Header())
		}
	}
	rec, called = run(cfg, "OPTIONS", "https://app.example.com", nil)
	if !called {
		t.Fatal("OPTIONS without Access-Control-Request-Method is not a preflight")
	}
}

func first(r *httptest.ResponseRecorder, _ bool) *httptest.ResponseRecorder { return r }

func TestWildcards(t *testing.T) {
	cfg := Config{AllowedOrigins: []string{"https://*.example.com"}}
	ok := []string{"https://a.example.com", "https://a.b.example.com"}
	bad := []string{"https://example.com", "http://a.example.com", "https://evilexample.com", "https://a.example.com.evil.io"}
	for _, o := range ok {
		if rec, _ := run(cfg, "GET", o, nil); rec.Header().Get("Access-Control-Allow-Origin") != o {
			t.Errorf("%s should be allowed", o)
		}
	}
	for _, o := range bad {
		if rec, _ := run(cfg, "GET", o, nil); rec.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("%s should not be allowed", o)
		}
	}
	rec, _ := run(Config{AllowedOrigins: []string{"*"}}, "GET", "https://any.site", nil)
	if rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("%v", rec.Header())
	}
}

func TestAllowOriginFuncAndHeaderWildcard(t *testing.T) {
	cfg := Config{AllowOriginFunc: func(o string) bool { return o == "https://dyn.example" }, AllowedHeaders: []string{"*"}}
	rec, _ := preflight(cfg, "https://dyn.example", "POST", "X-Anything, X-Else")
	if rec.Code != 204 || rec.Header().Get("Access-Control-Allow-Headers") != "X-Anything, X-Else" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	rec, _ = preflight(cfg, "https://other.example", "POST", "")
	if rec.Code != 403 {
		t.Fatalf("%d", rec.Code)
	}
}

func TestCredentialsWithWildcardOriginPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected a panic")
		}
	}()
	New(Config{AllowedOrigins: []string{"*"}, AllowCredentials: true})
}

func TestDefaultMethods(t *testing.T) {
	rec, _ := preflight(Config{AllowedOrigins: []string{"https://a.example"}}, "https://a.example", "POST", "")
	if rec.Code != 204 || rec.Header().Get("Access-Control-Allow-Methods") != "GET, HEAD, POST" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	if rec, _ = preflight(Config{AllowedOrigins: []string{"https://a.example"}}, "https://a.example", "DELETE", ""); rec.Code != 403 {
		t.Fatalf("%d", rec.Code)
	}
}
