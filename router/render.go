package router

import (
	"context"
	"net/http"
	"sync"
)

// RenderKey is a typed key for a request-scoped value that layouts, views
// and handlers read from the context, such as the shell of every page: the
// current user, the active nav item or the flash message. Set it once per
// request with Provide or WithValue, and read it anywhere the request context
// reaches, including a Renderer's Render.
type RenderKey[T any] struct {
	name string
}

// NewRenderKey returns a key. Keys compare by identity; name is for
// debugging.
func NewRenderKey[T any](name string) *RenderKey[T] {
	return &RenderKey[T]{name: name}
}

// String returns the key's name.
func (k *RenderKey[T]) String() string { return k.name }

// WithValue returns a copy of ctx that holds v under k.
func (k *RenderKey[T]) WithValue(ctx context.Context, v T) context.Context {
	return context.WithValue(ctx, k, func() T { return v })
}

// Lookup returns the value under k and whether one was set.
func (k *RenderKey[T]) Lookup(ctx context.Context) (T, bool) {
	if f, ok := ctx.Value(k).(func() T); ok {
		return f(), true
	}
	var zero T
	return zero, false
}

// Get returns the value under k, or the zero T.
func (k *RenderKey[T]) Get(ctx context.Context) T {
	v, _ := k.Lookup(ctx)
	return v
}

// Provide returns middleware that sets k for every request to what fn
// returns. fn runs at most once per request, on the first read, so a value
// that consumes state, such as taking a flash cookie, is only computed for
// requests that render it. The first read must happen before the response is
// written if fn sets headers; page routes render before writing, so reads
// from a view are safe. fn sees the request as it reaches this middleware:
// add Provide after the middleware whose context values it needs, such as
// the session.
func Provide[T any](k *RenderKey[T], fn func(w http.ResponseWriter, r *http.Request) T) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			get := sync.OnceValue(func() T { return fn(w, r) })
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), k, get)))
		})
	}
}
