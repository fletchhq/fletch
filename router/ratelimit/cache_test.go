package ratelimit

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type ttlCache struct {
	mu    sync.Mutex
	now   func() time.Time
	m     map[string]ttlEntry
	sets  int
	err   error
	ttlOK func(time.Duration) bool
}

type ttlEntry struct {
	val []byte
	exp time.Time
}

func newTTLCache(now func() time.Time) *ttlCache {
	return &ttlCache{now: now, m: map[string]ttlEntry{}}
}

func (c *ttlCache) Get(_ context.Context, key string) ([]byte, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.err != nil {
		return nil, false, c.err
	}
	e, ok := c.m[key]
	if !ok || !c.now().Before(e.exp) {
		return nil, false, nil
	}
	return e.val, true, nil
}

func (c *ttlCache) Set(_ context.Context, key string, val []byte, ttl time.Duration) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ttlOK != nil && !c.ttlOK(ttl) {
		return errors.New("bad ttl")
	}
	c.sets++
	c.m[key] = ttlEntry{val: append([]byte(nil), val...), exp: c.now().Add(ttl)}
	return nil
}

func TestCacheStoreWindow(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_000_000, 0)}
	c := newTTLCache(clock.now)
	c.ttlOK = func(d time.Duration) bool { return d > 0 && d <= time.Minute }
	s := NewCacheStore(c, WithCacheClock(clock.now), WithCachePrefix("rl:"))
	ctx := context.Background()

	for i := 1; i <= 3; i++ {
		res, err := s.Allow(ctx, "ip", 3, time.Minute)
		if err != nil || !res.Allowed || res.Remaining != 3-i || !res.Reset.Equal(clock.now().Add(time.Minute-time.Duration(i-1)*time.Second)) {
			t.Fatalf("request %d: %+v %v", i, res, err)
		}
		clock.add(time.Second)
	}
	res, err := s.Allow(ctx, "ip", 3, time.Minute)
	if err != nil || res.Allowed || res.Remaining != 0 || res.RetryAfter != 57*time.Second {
		t.Fatalf("over limit: %+v %v", res, err)
	}
	if other, _ := s.Allow(ctx, "other", 3, time.Minute); !other.Allowed || other.Remaining != 2 {
		t.Fatalf("keys must be independent: %+v", other)
	}
	if _, ok := c.m["rl:ip"]; !ok {
		t.Fatalf("prefix not applied: %v", c.m)
	}
	clock.add(57 * time.Second)
	if res, _ := s.Allow(ctx, "ip", 3, time.Minute); !res.Allowed || res.Remaining != 2 {
		t.Fatalf("after the window: %+v", res)
	}
}

func TestCacheStoreIgnoresStaleEntryTheCacheKept(t *testing.T) {
	clock := &fakeClock{t: time.Unix(0, 0)}
	c := newTTLCache(func() time.Time { return time.Unix(0, 0) })
	s := NewCacheStore(c, WithCacheClock(clock.now))
	ctx := context.Background()
	_, _ = s.Allow(ctx, "k", 1, time.Second)
	clock.add(2 * time.Second)
	if res, _ := s.Allow(ctx, "k", 1, time.Second); !res.Allowed {
		t.Fatalf("a window past its reset must start over even if the cache still holds it: %+v", res)
	}
	c.m["ratelimit:k"] = ttlEntry{val: []byte("garbage"), exp: time.Unix(100, 0)}
	if res, _ := s.Allow(ctx, "k", 1, time.Second); !res.Allowed {
		t.Fatalf("an unreadable entry must start a new window: %+v", res)
	}
}

func TestCacheStoreConcurrentAllowCountsExactly(t *testing.T) {
	c := newTTLCache(time.Now)
	s := NewCacheStore(c)
	var allowed atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res, err := s.Allow(context.Background(), "k", 50, time.Minute); err == nil && res.Allowed {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if n := allowed.Load(); n != 50 {
		t.Fatalf("allowed %d, want 50", n)
	}
	if c.sets != 50 {
		t.Fatalf("a limited request must not write: %d sets", c.sets)
	}
}

func TestCacheStoreErrorsFailClosed(t *testing.T) {
	c := newTTLCache(time.Now)
	c.err = errors.New("down")
	mw := New(5, time.Minute, WithStore(NewCacheStore(c)))
	rec := httptest.NewRecorder()
	mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("handler ran") })).
		ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code %d", rec.Code)
	}
	if _, err := NewCacheStore(c).Allow(context.Background(), "k", 0, time.Second); err == nil {
		t.Fatal("non-positive limit must fail")
	}
}
