package router

import (
	"context"
	"testing"
)

type ctxExchange struct {
	*fakeExchange
	ctx context.Context
}

func (x ctxExchange) Context() context.Context { return x.ctx }

// TestServeFastNoScopeUsesExchangeContext: with no FastScope, a typed
// route's context is the exchange's own, so it ends when the client goes
// away, rather than context.Background.
func TestServeFastNoScopeUsesExchangeContext(t *testing.T) {
	r := New()
	GetText(r, "", "/ctx", func(c *Ctx, _ *fastIn) (string, error) {
		select {
		case <-c.Context().Done():
			return "done:" + c.Context().Err().Error(), nil
		default:
			return "open", nil
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	x := ctxExchange{newFake("GET", "/ctx"), ctx}
	if !r.ServeFast(x, nil) {
		t.Fatal("not served")
	}
	if got := x.body.String(); got != "done:context canceled" {
		t.Fatalf("body %q, want the exchange's canceled context", got)
	}
	plain := newFake("GET", "/ctx")
	if !r.ServeFast(plain, nil) || plain.body.String() != "open" {
		t.Fatalf("exchange without a context: %q", plain.body.String())
	}
}
