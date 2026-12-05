// Package cachetest is the conformance suite every cache.Cache must pass.
package cachetest

import (
	"context"
	"fmt"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cache"
)

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private`)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// Run exercises a cache from newCache, which must use the given clock for
// expiry. Each subtest gets a fresh cache and a fresh virtual clock.
func Run(t *testing.T, newCache func(*testing.T, func() time.Time) cache.Cache) {
	t.Helper()

	ctx := context.Background()
	setup := func(t *testing.T) (cache.Cache, *clock) {
		t.Helper()

		clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		return newCache(t, clk.Now), clk
	}
	mustGet := func(t *testing.T, c cache.Cache, key string) ([]byte, bool) {
		t.Helper()
		v, ok, err := c.Get(ctx, key)
		if err != nil {
			t.Fatalf("Get(%q): %v", key, err)
		}
		return v, ok
	}

	t.Run("SetGet", func(t *testing.T) {
		c, _ := setup(t)
		if _, ok := mustGet(t, c, "k"); ok {
			t.Fatal("hit on empty cache")
		}
		if err := c.Set(ctx, "k", []byte("v"), 0); err != nil {
			t.Fatal(err)
		}
		if v, ok := mustGet(t, c, "k"); !ok || string(v) != "v" {
			t.Fatalf("got %q %v", v, ok)
		}
	})

	t.Run("EmptyAndBinaryValues", func(t *testing.T) {
		c, _ := setup(t)
		bin := []byte{0, 1, 2, 255, 0}
		_ = c.Set(ctx, "bin", bin, 0)
		_ = c.Set(ctx, "empty", []byte{}, 0)
		if v, ok := mustGet(t, c, "bin"); !ok || string(v) != string(bin) {
			t.Fatalf("bin: %v %v", v, ok)
		}
		if v, ok := mustGet(t, c, "empty"); !ok || len(v) != 0 {
			t.Fatalf("empty: %v %v", v, ok)
		}
	})

	t.Run("ValuesAreCopied", func(t *testing.T) {
		c, _ := setup(t)
		in := []byte("abc")
		_ = c.Set(ctx, "k", in, 0)
		in[0] = 'X'
		v, _ := mustGet(t, c, "k")
		if string(v) != "abc" {
			t.Fatalf("Set aliased caller's slice: %q", v)
		}
		v[0] = 'Y'
		v2, _ := mustGet(t, c, "k")
		if string(v2) != "abc" {
			t.Fatalf("Get aliased stored bytes: %q", v2)
		}
	})

	t.Run("Overwrite", func(t *testing.T) {
		c, _ := setup(t)
		_ = c.Set(ctx, "k", []byte("1"), 0)
		_ = c.Set(ctx, "k", []byte("2"), 0)
		if v, _ := mustGet(t, c, "k"); string(v) != "2" {
			t.Fatalf("got %q", v)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		c, _ := setup(t)
		_ = c.Set(ctx, "k", []byte("1"), 0)
		if err := c.Delete(ctx, "k"); err != nil {
			t.Fatal(err)
		}
		if _, ok := mustGet(t, c, "k"); ok {
			t.Fatal("hit after delete")
		}
		if err := c.Delete(ctx, "k"); err != nil {
			t.Fatalf("deleting missing key: %v", err)
		}
	})

	t.Run("TTLExpiry", func(t *testing.T) {
		c, clk := setup(t)
		_ = c.Set(ctx, "short", []byte("s"), time.Minute)
		_ = c.Set(ctx, "long", []byte("l"), time.Hour)
		_ = c.Set(ctx, "forever", []byte("f"), 0)
		clk.Advance(59 * time.Second)
		if _, ok := mustGet(t, c, "short"); !ok {
			t.Fatal("expired early")
		}
		clk.Advance(time.Second)
		if _, ok := mustGet(t, c, "short"); ok {
			t.Fatal("still present at TTL")
		}
		if _, ok := mustGet(t, c, "long"); !ok {
			t.Fatal("long expired early")
		}
		clk.Advance(24 * time.Hour)
		if _, ok := mustGet(t, c, "long"); ok {
			t.Fatal("long still present")
		}
		if _, ok := mustGet(t, c, "forever"); !ok {
			t.Fatal("zero TTL entry expired")
		}
	})

	t.Run("OverwriteResetsTTL", func(t *testing.T) {
		c, clk := setup(t)
		_ = c.Set(ctx, "k", []byte("1"), time.Minute)
		clk.Advance(50 * time.Second)
		_ = c.Set(ctx, "k", []byte("2"), time.Minute)
		clk.Advance(50 * time.Second)
		if v, ok := mustGet(t, c, "k"); !ok || string(v) != "2" {
			t.Fatalf("got %q %v", v, ok)
		}
		_ = c.Set(ctx, "k", []byte("3"), 0)
		clk.Advance(24 * time.Hour)
		if _, ok := mustGet(t, c, "k"); !ok {
			t.Fatal("overwrite with no TTL still expired")
		}
	})

	t.Run("CanceledContext", func(t *testing.T) {
		c, _ := setup(t)
		cc, cancel := context.WithCancel(ctx)
		cancel()
		if err := c.Set(cc, "k", []byte("1"), 0); err == nil {
			t.Fatal("Set on canceled context succeeded")
		}
		if _, _, err := c.Get(cc, "k"); err == nil {
			t.Fatal("Get on canceled context succeeded")
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		c, _ := setup(t)
		var wg sync.WaitGroup
		errs := make(chan error, 32)
		for i := range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := range 25 {
					key := fmt.Sprintf("k%d", j%5)
					want := fmt.Sprintf("v%d", i)
					if err := c.Set(ctx, key, []byte(want), time.Minute); err != nil {
						errs <- err
						return
					}
					v, ok, err := c.Get(ctx, key)
					if err != nil {
						errs <- err
						return
					}
					if ok && (len(v) < 2 || v[0] != 'v') {
						errs <- fmt.Errorf("corrupt value %q", v)
						return
					}
					if j%7 == 0 {
						if err := c.Delete(ctx, key); err != nil {
							errs <- err
							return
						}
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})

	t.Run("DescribeRedaction", func(t *testing.T) {
		c, _ := setup(t)
		d := c.Describe()
		if d.Provider == "" {
			t.Fatal("empty provider")
		}
		for k, v := range d.Settings {
			if sensitive.MatchString(k) && v != cache.Redacted && v != "" {
				t.Errorf("setting %q leaks value %q", k, v)
			}
			if sensitive.MatchString(v) && v != cache.Redacted {
				t.Errorf("setting %q value %q looks like a secret", k, v)
			}
		}
	})
}
