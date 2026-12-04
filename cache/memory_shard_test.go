package cache_test

import (
	"context"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cache"
)

func TestMemoryShardedStaysWithinBudget(t *testing.T) {
	ctx := context.Background()
	const max = 1 << 20
	c := cache.Memory(cache.WithMaxBytes(max))
	val := make([]byte, 16<<10)
	for i := range 500 {
		if err := c.Set(ctx, "k"+strconv.Itoa(i), val, 0); err != nil {
			t.Fatal(err)
		}
	}
	kept := 0
	for i := range 500 {
		if _, ok, _ := c.Get(ctx, "k"+strconv.Itoa(i)); ok {
			kept++
		}
	}
	if per := len(val) + 4; kept*per > max || kept < max/per/2 {
		t.Fatalf("kept %d entries of %d bytes in a %d byte cache", kept, per, max)
	}
	if _, ok, _ := c.Get(ctx, "k499"); !ok {
		t.Fatal("newest entry evicted")
	}
}

func TestMemoryLargeValueFitsAcrossShards(t *testing.T) {
	ctx := context.Background()
	c := cache.Memory(cache.WithMaxBytes(1 << 20))
	for i := range 64 {
		_ = c.Set(ctx, "s"+strconv.Itoa(i), make([]byte, 8<<10), 0)
	}
	big := make([]byte, 900<<10)
	if err := c.Set(ctx, "big", big, 0); err != nil {
		t.Fatal(err)
	}
	if v, ok, _ := c.Get(ctx, "big"); !ok || len(v) != len(big) {
		t.Fatal("a value larger than one shard's share was not kept")
	}
}

func TestMemoryUsedEntrySurvivesEviction(t *testing.T) {
	ctx := context.Background()
	c := cache.Memory(cache.WithMaxBytes(40))
	for _, k := range []string{"a", "b", "c", "d"} {
		_ = c.Set(ctx, k, []byte("123456789"), 0)
	}
	_, _, _ = c.Get(ctx, "a")
	_ = c.Set(ctx, "e", []byte("123456789"), 0)
	if _, ok, _ := c.Get(ctx, "a"); !ok {
		t.Fatal("recently read entry evicted")
	}
	if _, ok, _ := c.Get(ctx, "b"); ok {
		t.Fatal("b should have been evicted")
	}
}

func TestMemoryAppendGet(t *testing.T) {
	ctx := context.Background()
	c := cache.Memory(cache.WithClock(func() time.Time { return time.Unix(0, 0) }))
	_ = c.Set(ctx, "k", []byte("value"), 0)
	buf := make([]byte, 0, 64)
	got, ok, err := cache.AppendGet(ctx, c, append(buf, '['), "k")
	if err != nil || !ok || string(got) != "[value" {
		t.Fatalf("got %q %v %v", got, ok, err)
	}
	if got, ok, _ := cache.AppendGet(ctx, c, buf, "missing"); ok || len(got) != 0 {
		t.Fatalf("missing key: %q %v", got, ok)
	}
	allocs := testing.AllocsPerRun(100, func() {
		buf, _, _ = cache.AppendGet(ctx, c, buf[:0], "k")
	})
	if allocs != 0 {
		t.Fatalf("AppendGet allocated %v times", allocs)
	}
}

type getOnly struct{ cache.Cache }

func TestAppendGetFallsBackToGet(t *testing.T) {
	ctx := context.Background()
	c := getOnly{cache.Memory()}
	_ = c.Set(ctx, "k", []byte("v"), 0)
	if got, ok, err := cache.AppendGet(ctx, c, []byte("x"), "k"); err != nil || !ok || string(got) != "xv" {
		t.Fatalf("got %q %v %v", got, ok, err)
	}
}

func TestMemoryConcurrent(t *testing.T) {
	ctx := context.Background()
	c := cache.Memory(cache.WithMaxBytes(2 << 20))
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			buf := make([]byte, 0, 64)
			for i := range 2000 {
				k := strconv.Itoa((i * (g + 1)) % 500)
				switch i % 4 {
				case 0:
					_ = c.Set(ctx, k, []byte(k), time.Minute)
				case 1:
					_ = c.Delete(ctx, k)
				default:
					if v, ok, _ := c.Get(ctx, k); ok && string(v) != k {
						t.Errorf("key %s holds %q", k, v)
					}
					buf, _, _ = cache.AppendGet(ctx, c, buf[:0], k)
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkMemoryGetParallel(b *testing.B) {
	ctx := context.Background()
	c := cache.Memory()
	keys := make([]string, 10000)
	for i := range keys {
		keys[i] = "world:" + strconv.Itoa(i)
		_ = c.Set(ctx, keys[i], []byte(`{"id":1,"randomNumber":1234}`), 0)
	}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		buf := make([]byte, 0, 64)
		i := 0
		for pb.Next() {
			buf, _, _ = cache.AppendGet(ctx, c, buf[:0], keys[i%len(keys)])
			i += 7
		}
	})
}
