package techempower_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/fletchhq/fletch/bench/techempower/fletchapp"
)

// discardWriter is a reusable ResponseWriter, so a benchmark counts the
// handler's work and not a recorder's.
type discardWriter struct {
	h      http.Header
	status int
	n      int
}

func (w *discardWriter) Header() http.Header         { return w.h }
func (w *discardWriter) WriteHeader(code int)        { w.status = code }
func (w *discardWriter) Write(b []byte) (int, error) { w.n += len(b); return len(b), nil }

func (w *discardWriter) reset() {
	clear(w.h)
	w.status, w.n = 0, 0
}

// benchRoute serves target through the whole Fletch app handler: the outer
// handler, the default middleware, the router, the typed route, and the
// render, with an in-memory store in place of Postgres.
func benchRoute(b *testing.B, target string) {
	store := fletchapp.NewMemStore()
	app := fletchapp.New(store)
	if err := fletchapp.WarmCache(context.Background(), app, store); err != nil {
		b.Fatal(err)
	}
	h := app.Handler()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	w := &discardWriter{h: http.Header{}}
	h.ServeHTTP(w, req)
	if w.status != 0 && w.status != http.StatusOK || w.n == 0 {
		b.Fatalf("%s: status %d, %d bytes", target, w.status, w.n)
	}
	b.ReportAllocs()
	for b.Loop() {
		w.reset()
		h.ServeHTTP(w, req)
	}
}

func BenchmarkPlaintext(b *testing.B)       { benchRoute(b, "/plaintext") }
func BenchmarkJSON(b *testing.B)            { benchRoute(b, "/json") }
func BenchmarkFortunesCrest(b *testing.B)   { benchRoute(b, "/fortunes") }
func BenchmarkCachedWorlds100(b *testing.B) { benchRoute(b, "/cached-worlds?count=100") }
