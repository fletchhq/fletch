//go:build !fletchdebug

package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type discardWriter struct{ h http.Header }

func (w *discardWriter) Header() http.Header         { return w.h }
func (w *discardWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *discardWriter) WriteHeader(int)             {}

func TestServeWithoutObserverDoesNotAllocate(t *testing.T) {
	r := New()
	r.Handle("GET", "/u/{id}", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	r.Handle("GET", "/static", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	req := httptest.NewRequest("GET", "/static", nil)
	w := &discardWriter{h: http.Header{}}
	r.ServeHTTP(w, req)
	if allocs := testing.AllocsPerRun(100, func() { r.ServeHTTP(w, req) }); allocs != 0 {
		t.Fatalf("allocs = %v, want 0", allocs)
	}
}
