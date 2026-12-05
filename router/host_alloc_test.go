//go:build !fletchdebug

package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNormalizeHostCleanDoesNotAllocate(t *testing.T) {
	for _, h := range []string{"acme.platform.com", "localhost", "127.0.0.1", "acme.platform.com:8443", "acme.platform.com."} {
		if allocs := testing.AllocsPerRun(100, func() { NormalizeHost(h) }); allocs != 0 {
			t.Errorf("NormalizeHost(%q) allocs = %v, want 0", h, allocs)
		}
	}
}

// nopIn is zero-size and binds nothing, so the typed route's new(In) and
// Bind do not allocate and the tests measure routing alone.
type nopIn struct{ Public }

func (*nopIn) Bind(*Ctx) error { return nil }

func TestServeFastHostBlindDoesNotAllocate(t *testing.T) {
	r := New()
	GetText(r, "", "/u/{id}", func(*Ctx, *nopIn) (string, error) { return "ok", nil })
	x := newFake("GET", "/u/7")
	r.ServeFast(x, nil)
	if allocs := testing.AllocsPerRun(100, func() {
		x.body.Reset()
		r.ServeFast(x, nil)
	}); allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}

func TestServeFastHostRoutedDoesNotAllocate(t *testing.T) {
	r := New()
	GetText(r.Host("{site}.platform.com"), "", "/u/{id}", func(*Ctx, *nopIn) (string, error) { return "ok", nil })
	x := &hostFake{fakeExchange: newFake("GET", "/u/7"), host: "acme.platform.com"}
	if !r.ServeFast(x, nil) {
		t.Fatal("not served fast")
	}
	if allocs := testing.AllocsPerRun(100, func() {
		x.body.Reset()
		r.ServeFast(x, nil)
	}); allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}

func TestServeHostRoutedDoesNotAllocate(t *testing.T) {
	r := New()
	noop := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	r.Host("admin.platform.com").Handle("GET", "/static", noop)
	r.Host("{site}.platform.com").Handle("GET", "/static", noop)
	r.Handle("GET", "/healthz", noop)
	w := &discardWriter{h: http.Header{}}
	for _, host := range []string{"admin.platform.com", "acme.platform.com"} {
		req := httptest.NewRequest("GET", "/static", nil)
		req.Host = host
		r.ServeHTTP(w, req)
		if allocs := testing.AllocsPerRun(100, func() { r.ServeHTTP(w, req) }); allocs != 0 {
			t.Errorf("host %s: allocs = %v, want 0", host, allocs)
		}
	}
}

func BenchmarkServeHTTPHostBlind(b *testing.B) {
	r := New()
	r.Handle("GET", "/u/{id}", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/u/7", nil)
	w := &discardWriter{h: http.Header{}}
	b.ReportAllocs()
	for b.Loop() {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkServeHTTPHostParam(b *testing.B) {
	r := New()
	r.Host("{site}.platform.com").Handle("GET", "/u/{id}", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/u/7", nil)
	req.Host = "acme.platform.com"
	w := &discardWriter{h: http.Header{}}
	b.ReportAllocs()
	for b.Loop() {
		r.ServeHTTP(w, req)
	}
}

func BenchmarkNormalizeHost(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		NormalizeHost("acme.platform.com")
	}
}

func BenchmarkServeFastHostBlind(b *testing.B) {
	r := New()
	GetText(r, "", "/u/{id}", func(*Ctx, *nopIn) (string, error) { return "ok", nil })
	x := newFake("GET", "/u/7")
	b.ReportAllocs()
	for b.Loop() {
		x.body.Reset()
		r.ServeFast(x, nil)
	}
}
