package secure

import (
	"crypto/tls"
	"github.com/fletchhq/fletch/router"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

func serve(cfg Config, mutate func(*http.Request)) (*httptest.ResponseRecorder, string) {
	var nonce string
	h := New(cfg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { nonce = Nonce(r.Context()) }))
	req := httptest.NewRequest("GET", "/", nil)
	if mutate != nil {
		mutate(req)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, nonce
}

func TestDefaultHeaders(t *testing.T) {
	rec, nonce := serve(Default(), func(r *http.Request) { r.TLS = &tls.ConnectionState{} })
	h := rec.Header()
	want := map[string]string{
		"Strict-Transport-Security": "max-age=63072000; includeSubDomains",
		"X-Content-Type-Options":    "nosniff",
		"X-Frame-Options":           "DENY",
		"Referrer-Policy":           "strict-origin-when-cross-origin",
		"Permissions-Policy":        "camera=(), microphone=(), geolocation=()",
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, h.Get(k), v)
		}
	}
	csp := h.Get("Content-Security-Policy")
	if !strings.Contains(csp, "script-src 'self' 'nonce-"+nonce+"'") || !strings.Contains(csp, "style-src 'self' 'nonce-"+nonce+"'") || !strings.Contains(csp, "frame-ancestors 'none'") || strings.Contains(csp, "{nonce}") {
		t.Fatalf("csp %q nonce %q", csp, nonce)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9+/]{22}$`).MatchString(nonce) {
		t.Fatalf("nonce %q is not 16 random bytes in base64", nonce)
	}
}

func TestNonceIsFreshPerRequest(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		_, n := serve(Default(), nil)
		if n == "" || seen[n] {
			t.Fatalf("nonce %q repeated or empty", n)
		}
		seen[n] = true
	}
}

func TestHSTSOnlyOverHTTPS(t *testing.T) {
	if rec, _ := serve(Default(), nil); rec.Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("HSTS sent over plain HTTP")
	}
	rec, _ := serve(Default(), func(r *http.Request) { r.Header.Set("X-Forwarded-Proto", "https") })
	if rec.Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("HSTS sent for a raw X-Forwarded-Proto")
	}
	for peer, want := range map[string]bool{"10.0.0.1:1": true, "203.0.113.9:1": false} {
		h := router.ForwardedHeaders(router.PrivateRanges, router.WithForwardedProto())(New(Default())(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})))
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = peer
		req.Header.Set("X-Forwarded-Proto", "https")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Strict-Transport-Security") != ""; got != want {
			t.Fatalf("%s: HSTS=%v want %v", peer, got, want)
		}
	}
	cfg := Config{HSTSMaxAge: time.Hour, HSTSSubdomains: true, HSTSPreload: true}
	rec, _ = serve(cfg, func(r *http.Request) { r.TLS = &tls.ConnectionState{} })
	if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=3600; includeSubDomains; preload" {
		t.Fatal(got)
	}
}

func TestZeroConfigSetsNothing(t *testing.T) {
	rec, nonce := serve(Config{}, nil)
	if len(rec.Header()) != 0 {
		t.Fatalf("%v", rec.Header())
	}
	if nonce == "" {
		t.Fatal("the nonce is still available to handlers")
	}
}

func TestFrameAncestorsDerivedFromFrameOptions(t *testing.T) {
	rec, _ := serve(Config{FrameOptions: "sameorigin", CSP: map[string][]string{"default-src": {"'self'"}}}, nil)
	if got := rec.Header().Get("Content-Security-Policy"); got != "default-src 'self'; frame-ancestors 'self'" {
		t.Fatal(got)
	}
	if rec.Header().Get("X-Frame-Options") != "SAMEORIGIN" {
		t.Fatal(rec.Header())
	}
	rec, _ = serve(Config{FrameOptions: "DENY", CSP: map[string][]string{"frame-ancestors": {"https://partner.example"}}}, nil)
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors https://partner.example" {
		t.Fatal(got)
	}
}

func TestCSPReportOnly(t *testing.T) {
	cfg := Default()
	cfg.CSPReportOnly = true
	rec, _ := serve(cfg, nil)
	if rec.Header().Get("Content-Security-Policy") != "" || rec.Header().Get("Content-Security-Policy-Report-Only") == "" {
		t.Fatalf("%v", rec.Header())
	}
}

func TestNonceWithoutMiddleware(t *testing.T) {
	if Nonce(httptest.NewRequest("GET", "/", nil).Context()) != "" {
		t.Fatal("nonce without middleware")
	}
}
