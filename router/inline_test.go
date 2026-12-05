package router

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"
)

// bareIn binds nothing, so the routes in these tests skip reflection.
type bareIn struct{ Public }

func (*bareIn) Bind(*Ctx) error { return nil }

func TestInlineMarksTypedRoutes(t *testing.T) {
	r := New()
	GetText(r.Inline(), "", "/plaintext", func(*Ctx, *bareIn) (string, error) { return "hi", nil })
	GetText(r.Inline().Group("/g"), "", "/{id}", func(*Ctx, *bareIn) (string, error) { return "g", nil })
	GetText(r, "", "/db", func(*Ctx, *bareIn) (string, error) { return "db", nil })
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
	GetText(r.Inline(), "", "/plaintext", func(*Ctx, *bareIn) (string, error) { return "hi", nil })
	if r.InlineFast(newFake(http.MethodGet, "/plaintext")) {
		t.Error("InlineFast true on a router ServeFast refuses")
	}
	r = New()
	r.Use(func(h http.Handler) http.Handler { return h })
	GetText(r.Inline(), "", "/plaintext", func(*Ctx, *bareIn) (string, error) { return "hi", nil })
	if r.InlineFast(newFake(http.MethodGet, "/plaintext")) {
		t.Error("InlineFast true for a route with net/http middleware")
	}
}

type ownAuthValue struct{ Public }

func (ownAuthValue) Authorize(context.Context) error { return errors.New("no") }

type ownAuthPtr struct{ Public }

func (*ownAuthPtr) Authorize(context.Context) error { return errors.New("no") }

type policy struct{}

func (policy) Authorize(context.Context) error { return errors.New("no") }

type deepPolicy struct{ policy }

type publicOverDeep struct {
	Public
	deepPolicy
}

type onlyPolicy struct{ policy }

func TestAuthorizeIsPublic(t *testing.T) {
	for typ, want := range map[reflect.Type]bool{
		reflect.TypeFor[bareIn]():          true,
		reflect.TypeFor[publicOverDeep]():  true,
		reflect.TypeFor[ownAuthValue]():    false,
		reflect.TypeFor[ownAuthPtr]():      false,
		reflect.TypeFor[onlyPolicy]():      false,
		reflect.TypeFor[struct{ X int }](): false,
	} {
		if got := authorizeIsPublic(typ); got != want {
			t.Errorf("authorizeIsPublic(%v) = %v, want %v", typ, got, want)
		}
	}
}

type genericOwn[T any] struct {
	Public
	v T
}

func (genericOwn[T]) Authorize(context.Context) error { return errors.New("no") }

type genericPublic[T any] struct {
	Public
	v T
}

func TestAuthorizeIsPublicGeneric(t *testing.T) {
	if authorizeIsPublic(reflect.TypeFor[genericOwn[int]]()) {
		t.Error("a generic input's own Authorize taken for Public's")
	}
	if !authorizeIsPublic(reflect.TypeFor[genericPublic[int]]()) {
		t.Error("a generic input's promoted Public.Authorize not recognized")
	}
	_, _ = genericPublic[int]{}.v, genericOwn[int]{}.v
	_ = publicOverDeep{}.deepPolicy
}

func (*ownAuthPtr) Bind(*Ctx) error { return nil }
