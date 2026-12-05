package redis

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/fletchhq/fletch/router/ratelimit"
	goredis "github.com/redis/go-redis/v9"
)

func newStore(t *testing.T, opts ...Option) (*Store, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	c := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c.Close() })
	return New(c, opts...), mr
}

func TestAllowCountsAndLimits(t *testing.T) {
	s, mr := newStore(t)
	ctx := context.Background()
	for i := 1; i <= 3; i++ {
		r, err := s.Allow(ctx, "k", 3, time.Minute)
		if err != nil || !r.Allowed || r.Limit != 3 || r.Remaining != 3-i {
			t.Fatalf("call %d: %+v %v", i, r, err)
		}
		if r.Reset.Before(time.Now()) || r.Reset.After(time.Now().Add(time.Minute+time.Second)) {
			t.Fatalf("reset %v", r.Reset)
		}
	}
	r, err := s.Allow(ctx, "k", 3, time.Minute)
	if err != nil || r.Allowed || r.Remaining != 0 || r.RetryAfter <= 0 || r.RetryAfter > time.Minute {
		t.Fatalf("over limit: %+v %v", r, err)
	}
	if v, _ := mr.Get("fletch:ratelimit:k"); v != "3" {
		t.Fatalf("rejected requests must not raise the counter, got %s", v)
	}
	if ttl := mr.TTL("fletch:ratelimit:k"); ttl <= 0 || ttl > time.Minute {
		t.Fatalf("ttl %v", ttl)
	}
}

func TestWindowExpiresAndKeysAreIndependent(t *testing.T) {
	s, mr := newStore(t, Prefix("p:"))
	ctx := context.Background()
	_, _ = s.Allow(ctx, "a", 1, time.Second)
	if r, _ := s.Allow(ctx, "a", 1, time.Second); r.Allowed {
		t.Fatal("second request in window allowed")
	}
	if r, _ := s.Allow(ctx, "b", 1, time.Second); !r.Allowed {
		t.Fatal("other key limited")
	}
	mr.FastForward(1100 * time.Millisecond)
	if r, _ := s.Allow(ctx, "a", 1, time.Second); !r.Allowed {
		t.Fatal("window did not reset")
	}
	if !mr.Exists("p:a") {
		t.Fatal("prefix not applied")
	}
}

func TestSelfHealsKeyWithoutTTL(t *testing.T) {
	s, mr := newStore(t)
	_ = mr.Set("fletch:ratelimit:stuck", "5")
	r, err := s.Allow(context.Background(), "stuck", 5, time.Minute)
	if err != nil || r.Allowed || r.RetryAfter != time.Minute {
		t.Fatalf("%+v %v", r, err)
	}
	if mr.TTL("fletch:ratelimit:stuck") <= 0 {
		t.Fatal("a counter with no expiry would limit the key forever")
	}
}

func TestConcurrentAllowIsAtomic(t *testing.T) {
	s, _ := newStore(t)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := s.Allow(context.Background(), "hot", 10, time.Minute); err == nil && r.Allowed {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 10 {
		t.Fatalf("allowed %d, want exactly 10", allowed.Load())
	}
}

func TestErrorsSurface(t *testing.T) {
	s, mr := newStore(t)
	mr.Close()
	if _, err := s.Allow(context.Background(), "k", 1, time.Second); err == nil {
		t.Fatal("expected a connection error")
	}
	if _, err := s.Allow(context.Background(), "k", 0, time.Second); err == nil {
		t.Fatal("expected a limit error")
	}
}

func TestMiddlewareIntegration(t *testing.T) {
	s, _ := newStore(t)
	h := ratelimit.New(2, time.Minute, ratelimit.WithStore(s))(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	codes := []int{}
	for i := 0; i < 3; i++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/", nil)
		req.RemoteAddr = "203.0.113.1:5000"
		h.ServeHTTP(rec, req)
		codes = append(codes, rec.Code)
		if i == 2 && rec.Header().Get("Retry-After") == "" {
			t.Fatal("no Retry-After")
		}
	}
	if codes[0] != 200 || codes[1] != 200 || codes[2] != 429 {
		t.Fatalf("%v", codes)
	}
}
