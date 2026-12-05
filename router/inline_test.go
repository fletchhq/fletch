package router

import (
	"net/http"
	"testing"
)

func TestInlineMarksTypedRoutes(t *testing.T) {
	r := New()
	GetText(r.Inline(), "", "/plaintext", func(*Ctx, *nopIn) (string, error) { return "hi", nil })
	GetText(r.Inline().Group("/g"), "", "/{id}", func(*Ctx, *nopIn) (string, error) { return "g", nil })
	GetText(r, "", "/db", func(*Ctx, *nopIn) (string, error) { return "db", nil })
	r.Inline().Handle(http.MethodGet, "/std", http.NotFoundHandler())

	for target, want := range map[string]bool{
		"/plaintext": true,
		"/g/7":       true,
		"/db":        false,
		"/std":       false,
		"/missing":   false,
	} {
		if got := r.InlineFast(newFake(http.MethodGet, target)); got != want {
			t.Errorf("InlineFast(%s) = %v, want %v", target, got, want)
		}
	}
	if r.InlineFast(newFake(http.MethodPost, "/plaintext")) {
		t.Error("InlineFast matched a POST to a GET route")
	}
	inline := map[string]bool{}
	for _, rt := range r.RouteTable() {
		inline[rt.Path] = rt.Inline
	}
	if !inline["/plaintext"] || !inline["/g/{id}"] || inline["/db"] || inline["/std"] {
		t.Errorf("RouteTable inline flags: %v", inline)
	}
	x := newFake(http.MethodGet, "/plaintext")
	if !r.ServeFast(x, nil) || x.body.String() != "hi" {
		t.Fatalf("ServeFast of an inline route: %q", x.body.String())
	}
}

func TestInlineFastNeedsTheFastPath(t *testing.T) {
	r := New(WithObserver(nopObserver{}))
	GetText(r.Inline(), "", "/plaintext", func(*Ctx, *nopIn) (string, error) { return "hi", nil })
	if r.InlineFast(newFake(http.MethodGet, "/plaintext")) {
		t.Error("InlineFast true on a router ServeFast refuses")
	}
	r = New()
	r.Use(func(h http.Handler) http.Handler { return h })
	GetText(r.Inline(), "", "/plaintext", func(*Ctx, *nopIn) (string, error) { return "hi", nil })
	if r.InlineFast(newFake(http.MethodGet, "/plaintext")) {
		t.Error("InlineFast true for a route with net/http middleware")
	}
}
