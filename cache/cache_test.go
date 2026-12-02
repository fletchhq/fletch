package cache_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/cache/cachetest"
)

func TestMemory(t *testing.T) {
	cachetest.Run(t, func(_ *testing.T, now func() time.Time) cache.Cache {
		return cache.Memory(cache.WithClock(now))
	})
}

func TestMemoryDefaults(t *testing.T) {
	d := cache.Memory().Describe()
	if d.Provider != "cache.memory" || d.Settings["max_bytes"] != fmt.Sprint(64<<20) {
		t.Fatalf("describe = %+v", d)
	}
}

func TestMemoryLRUEviction(t *testing.T) {
	ctx := context.Background()
	c := cache.Memory(cache.WithMaxBytes(30))
	set := func(k string) {
		if err := c.Set(ctx, k, []byte(strings.Repeat("x", 9)), 0); err != nil {
			t.Fatal(err)
		}
	}
	has := func(k string) bool {
		_, ok, _ := c.Get(ctx, k)
		return ok
	}
	set("a")
	set("b")
	set("c")
	if !has("a") {
		t.Fatal("a evicted early")
	}
	set("d")
	if has("b") {
		t.Fatal("b should be the least recently used")
	}
	if !has("a") || !has("c") || !has("d") {
		t.Fatal("recently used entries evicted")
	}
}

func TestMemoryOversizedValueIsNotStored(t *testing.T) {
	ctx := context.Background()
	c := cache.Memory(cache.WithMaxBytes(10))
	_ = c.Set(ctx, "k", []byte("ok"), 0)
	if err := c.Set(ctx, "k", []byte(strings.Repeat("x", 50)), 0); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := c.Get(ctx, "k"); ok {
		t.Fatal("stale value survived an oversized overwrite")
	}
}

func TestSQLiteRejectsBadConfigWithoutIO(t *testing.T) {
	ctx := context.Background()
	if _, _, err := cache.SQLite(nil).Get(ctx, "k"); err == nil {
		t.Fatal("nil db accepted")
	}
}
