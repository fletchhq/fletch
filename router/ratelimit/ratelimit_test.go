package ratelimit

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

var ok = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("ok")) })

func send(h http.Handler, method, ip string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/login", nil)
	req.RemoteAddr = ip + ":1234"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestLimitHeadersAndReset(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	h := New(3, time.Minute, WithStore(NewMemoryStore(WithClock(clock.now))))(ok)

	for i := 1; i <= 3; i++ {
		rec := send(h, "POST", "10.0.0.1")
		if rec.Code != 200 {
			t.Fatalf("request %d: %d", i, rec.Code)
		}
		if got := rec.Header().Get("X-RateLimit-Remaining"); got != strconv.Itoa(3-i) {
			t.Fatalf("request %d remaining = %q", i, got)
		}
		if rec.Header().Get("X-RateLimit-Limit") != "3" || rec.Header().Get("X-RateLimit-Reset") != "1000060" {
			t.Fatalf("headers %v", rec.Header())
		}
		if rec.Header().Get("Retry-After") != "" {
			t.Fatalf("Retry-After on an allowed request")
		}
	}
	clock.add(20*time.Second + 500*time.Millisecond)
	rec := send(h, "POST", "10.0.0.1")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") != "40" || rec.Header().Get("X-RateLimit-Remaining") != "0" {
		t.Fatalf("limited: %d %v", rec.Code, rec.Header())
	}
	if rec := send(h, "POST", "10.0.0.2"); rec.Code != 200 {
		t.Fatalf("other key limited: %d", rec.Code)
	}
	clock.add(40 * time.Second)
	if rec := send(h, "POST", "10.0.0.1"); rec.Code != 200 || rec.Header().Get("X-RateLimit-Remaining") != "2" {
		t.Fatalf("after reset: %d %v", rec.Code, rec.Header())
	}
}

func TestOptions(t *testing.T) {
	var limited atomic.Int32
	h := New(1, time.Hour,
		WithMethods(http.MethodPost),
		WithKeyFunc(func(r *http.Request) string { return r.Header.Get("X-Email") }),
		WithOnLimited(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			limited.Add(1)
			w.WriteHeader(http.StatusTeapot)
		})),
	)(ok)
	req := func(method, email string) int {
		r := httptest.NewRequest(method, "/", nil)
		r.Header.Set("X-Email", email)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec.Code
	}
	if req("POST", "a@x") != 200 || req("POST", "a@x") != http.StatusTeapot || limited.Load() != 1 {
		t.Fatal("POST not limited by email")
	}
	for range 2 {
		if req("GET", "a@x") != 200 {
			t.Fatal("GET should not be counted")
		}
	}
	for range 2 {
		if req("POST", "") != 200 {
			t.Fatal("an empty key should not be limited")
		}
	}
	if req("POST", "b@x") != 200 {
		t.Fatal("keys are independent")
	}
}

type failingStore struct{}

func (failingStore) Allow(context.Context, string, int, time.Duration) (Result, error) {
	return Result{}, errors.New("redis down")
}

func TestStoreErrorFailsClosed(t *testing.T) {
	h := New(10, time.Minute, WithStore(failingStore{}))(ok)
	if rec := send(h, "GET", "10.0.0.1"); rec.Code != 500 || rec.Body.String() == "ok" {
		t.Fatalf("%d %q", rec.Code, rec.Body.String())
	}
}

func TestSweepDropsExpiredWindows(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	s := NewMemoryStore(WithClock(clock.now))
	ctx := context.Background()
	for i := range 100 {
		_, _ = s.Allow(ctx, fmt.Sprint("k", i), 5, 10*time.Second)
	}
	clock.add(30 * time.Second)
	_, _ = s.Allow(ctx, "k0", 5, 10*time.Second)
	if n := len(s.entries); n != 100 {
		t.Fatalf("swept before a minute passed: %d entries", n)
	}
	clock.add(time.Minute)
	_, _ = s.Allow(ctx, "fresh", 5, 10*time.Second)
	if n := len(s.entries); n != 1 {
		t.Fatalf("entries after sweep = %d, want 1", n)
	}
}

func TestClientIP(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "[2001:db8::1]:443"
	r.Header.Set("X-Forwarded-For", "6.6.6.6")
	if got := ClientIP(r); got != "2001:db8::1" {
		t.Fatalf("ClientIP = %q", got)
	}
	r.RemoteAddr = "unix"
	if got := ClientIP(r); got != "unix" {
		t.Fatalf("ClientIP = %q", got)
	}
}

func TestConcurrentAllowCountsExactly(t *testing.T) {
	h := New(100, time.Hour)(ok)
	var allowed, denied atomic.Int32
	var wg sync.WaitGroup
	for g := range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 20 {
				switch send(h, "POST", "10.0.0.1").Code {
				case 200:
					allowed.Add(1)
				case http.StatusTooManyRequests:
					denied.Add(1)
				}
				send(h, "POST", fmt.Sprint("10.1.0.", g))
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 100 || denied.Load() != 900 {
		t.Fatalf("allowed %d, denied %d; want 100, 900", allowed.Load(), denied.Load())
	}
}

func TestNewPanicsOnBadLimits(t *testing.T) {
	for _, tt := range []struct {
		limit int
		d     time.Duration
	}{{0, time.Second}, {1, 0}} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("New(%d, %v) should panic", tt.limit, tt.d)
				}
			}()
			New(tt.limit, tt.d)
		}()
	}
}

func TestMaxKeysBoundsDistinctKeyFlood(t *testing.T) {
	now := time.Unix(0, 0)
	s := NewMemoryStore(WithClock(func() time.Time { return now }), WithMaxKeys(50))
	ctx := context.Background()
	for i := range 10_000 {
		now = now.Add(time.Millisecond)
		if _, err := s.Allow(ctx, strconv.Itoa(i), 1, time.Hour); err != nil {
			t.Fatal(err)
		}
		if n := len(s.entries); n > 50 {
			t.Fatalf("after %d keys the store holds %d, max 50", i+1, n)
		}
	}
	res, _ := s.Allow(ctx, "9999", 1, time.Hour)
	if res.Allowed {
		t.Fatal("the newest key was evicted instead of the oldest")
	}
	res, _ = s.Allow(ctx, "0", 1, time.Hour)
	if !res.Allowed {
		t.Fatal("the oldest key was kept past capacity")
	}
}

func TestMaxKeysPrefersExpiredEntries(t *testing.T) {
	now := time.Unix(0, 0)
	s := NewMemoryStore(WithClock(func() time.Time { return now }), WithMaxKeys(3))
	ctx := context.Background()
	_, _ = s.Allow(ctx, "long", 1, time.Hour)
	_, _ = s.Allow(ctx, "short1", 1, time.Second)
	_, _ = s.Allow(ctx, "short2", 1, time.Second)
	now = now.Add(2 * time.Second)
	_, _ = s.Allow(ctx, "new", 1, time.Hour)
	if res, _ := s.Allow(ctx, "long", 1, time.Hour); res.Allowed {
		t.Fatal("a live window was evicted while expired ones remained")
	}
	if n := len(s.entries); n > 3 {
		t.Fatalf("entries = %d", n)
	}
}

func TestDefaultMaxKeys(t *testing.T) {
	if s := NewMemoryStore(); s.maxKeys != DefaultMaxKeys {
		t.Fatalf("maxKeys = %d", s.maxKeys)
	}
}
