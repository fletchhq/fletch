package router

import (
	"context"
	"net/http"
	"testing"
)

type lazyScope struct {
	entered, built, exited int
	exitCtx                context.Context
}

type lazyKey struct{}

func (s *lazyScope) Enter(FastExchange) context.Context {
	panic("Enter called on a LazyFastScope")
}

func (s *lazyScope) EnterLazy(x FastExchange) {
	s.entered++
	x.SetHeader("X-Lazy", "1")
}

func (s *lazyScope) Context(FastExchange) context.Context {
	s.built++
	return context.WithValue(context.Background(), lazyKey{}, "lazy")
}

func (s *lazyScope) Exit(ctx context.Context, _ FastExchange, _ any) {
	s.exited++
	s.exitCtx = ctx
}

func (s *lazyScope) ResponseWriter(_ context.Context, w http.ResponseWriter) http.ResponseWriter {
	return w
}

// TestLazyFastScopeBuildsContextOnDemand: a route that never needs its
// request context gets none built; one that reads it, its request, or its
// writer gets it built once, and Exit sees what was built.
func TestLazyFastScopeBuildsContextOnDemand(t *testing.T) {
	r := New()
	GetText(r, "", "/plain", func(*Ctx, *bareIn) (string, error) { return "plain", nil })
	GetText(r, "", "/ctx", func(c *Ctx, _ *bareIn) (string, error) {
		v, _ := c.Context().Value(lazyKey{}).(string)
		w, _ := c.Request().Context().Value(lazyKey{}).(string)
		return v + "," + w, nil
	})
	GetText(r, "", "/rw", func(c *Ctx, _ *bareIn) (string, error) {
		_ = c.ResponseWriter()
		return "", nil
	})
	GetText(r, "", "/auth", func(*Ctx, *ownAuthPtr) (string, error) { return "unreachable", nil })

	s := &lazyScope{}
	x := newFake(http.MethodGet, "/plain")
	if !r.ServeFast(x, s) || x.body.String() != "plain" || x.headers["X-Lazy"] != "1" {
		t.Fatalf("plain: %q %v", x.body.String(), x.headers)
	}
	if s.entered != 1 || s.built != 0 || s.exited != 1 || s.exitCtx != nil {
		t.Fatalf("plain route: entered %d built %d exited %d ctx %v", s.entered, s.built, s.exited, s.exitCtx)
	}

	s = &lazyScope{}
	x = newFake(http.MethodGet, "/ctx")
	if !r.ServeFast(x, s) || x.body.String() != "lazy,lazy" {
		t.Fatalf("ctx route body %q", x.body.String())
	}
	if s.built != 1 || s.exitCtx == nil || s.exitCtx.Value(lazyKey{}) != "lazy" {
		t.Fatalf("ctx route: built %d, exit ctx %v", s.built, s.exitCtx)
	}

	s = &lazyScope{}
	r.ServeFast(newFake(http.MethodGet, "/rw"), s)
	if s.built != 1 || s.exitCtx == nil {
		t.Fatalf("ResponseWriter route: built %d", s.built)
	}

	s = &lazyScope{}
	x = newFake(http.MethodGet, "/auth")
	r.ServeFast(x, s)
	if s.built != 1 || x.status != http.StatusForbidden {
		t.Fatalf("own Authorize: built %d, status %d", s.built, x.status)
	}
}
