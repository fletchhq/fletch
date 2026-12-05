package redis_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/cache/cachetest"
	"github.com/fletchhq/fletch/cache/redis"
)

type synced struct {
	*redis.Cache
	mu   sync.Mutex
	mr   *miniredis.Miniredis
	now  func() time.Time
	last time.Time
}

func (s *synced) sync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.now()
	if d := n.Sub(s.last); d > 0 {
		s.mr.FastForward(d)
	}
	s.last = n
}

func (s *synced) Get(ctx context.Context, k string) ([]byte, bool, error) {
	s.sync()
	return s.Cache.Get(ctx, k)
}

func (s *synced) Set(ctx context.Context, k string, v []byte, ttl time.Duration) error {
	s.sync()
	return s.Cache.Set(ctx, k, v, ttl)
}

func TestConformance(t *testing.T) {
	cachetest.Run(t, func(t *testing.T, now func() time.Time) cache.Cache {
		t.Helper()

		mr := miniredis.RunT(t)
		c := redis.New(redis.Addr(mr.Addr()), redis.Prefix("t:"))
		t.Cleanup(func() { c.Close() })
		return &synced{Cache: c, mr: mr, now: now, last: now()}
	})
}

func TestTTLExpiresInServer(t *testing.T) {
	mr := miniredis.RunT(t)
	c := redis.New(redis.Addr(mr.Addr()), redis.Prefix("p:"))
	defer c.Close()
	ctx := context.Background()
	if err := c.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if got := mr.TTL("p:k"); got != time.Minute {
		t.Fatalf("ttl = %v", got)
	}
	mr.FastForward(time.Minute)
	if _, ok, _ := c.Get(ctx, "k"); ok {
		t.Fatal("hit after ttl")
	}
	_ = c.Set(ctx, "n", []byte("v"), 0)
	if got := mr.TTL("p:n"); got != 0 {
		t.Fatalf("ttl = %v", got)
	}
}

func TestPrefixAndDB(t *testing.T) {
	mr := miniredis.RunT(t)
	c := redis.New(redis.Addr(mr.Addr()), redis.Prefix("app:"), redis.DB(3))
	defer c.Close()
	if err := c.Set(context.Background(), "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	if v, err := mr.DB(3).Get("app:k"); err != nil || v != "v" {
		t.Fatalf("got %q %v", v, err)
	}
	if mr.DB(0).Exists("app:k") {
		t.Fatal("key leaked into db 0")
	}
	if err := c.Delete(context.Background(), "k"); err != nil {
		t.Fatal(err)
	}
	if mr.DB(3).Exists("app:k") {
		t.Fatal("not deleted")
	}
}

func TestURLAndAuth(t *testing.T) {
	mr := miniredis.RunT(t)
	mr.RequireUserAuth("u", "s3cr3t-pw")
	c := redis.New(redis.URL("redis://u:s3cr3t-pw@" + mr.Addr() + "/2"))
	defer c.Close()
	ctx := context.Background()
	if err := c.Set(ctx, "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := c.Get(ctx, "k"); err != nil || !ok || string(v) != "v" {
		t.Fatalf("got %q %v %v", v, ok, err)
	}
	bad := redis.New(redis.Addr(mr.Addr()), redis.Username("u"), redis.Password("wrong"))
	defer bad.Close()
	if err := bad.Set(ctx, "k", []byte("v"), 0); err == nil {
		t.Fatal("wrong password accepted")
	}
}

func TestDescribeRedactsCredentials(t *testing.T) {
	c := redis.New(redis.URL("redis://user:hunter2@cache.example:6380/4"), redis.Prefix("x:"))
	defer c.Close()
	d := c.Describe()
	if d.Provider != "cache.redis" || d.Settings["addr"] != "cache.example:6380" || d.Settings["db"] != "4" {
		t.Fatalf("%+v", d)
	}
	if d.Settings["password"] != cache.Redacted {
		t.Fatalf("password = %q", d.Settings["password"])
	}
	for k, v := range d.Settings {
		if strings.Contains(v, "hunter2") || strings.Contains(k, "hunter2") {
			t.Fatalf("leak in %s=%s", k, v)
		}
	}
	d2 := redis.New(redis.Addr("h:1"), redis.Password("pw")).Describe()
	if d2.Settings["password"] != cache.Redacted {
		t.Fatalf("%+v", d2)
	}
}

func TestInvalidURLDoesNotLeak(t *testing.T) {
	c := redis.New(redis.URL("redis://user:hunter2@host:notaport"))
	defer c.Close()
	_, _, err := c.Get(context.Background(), "k")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(strings.Join(mapVals(c.Describe().Settings), " "), "hunter2") {
		t.Fatal("leak")
	}
}

func mapVals(m map[string]string) []string {
	var out []string
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

func TestNewDoesNoIO(t *testing.T) {
	start := time.Now()
	c := redis.New(redis.Addr("127.0.0.1:1"))
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("constructor blocked")
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	c2 := redis.New(redis.Addr("127.0.0.1:1"))
	defer c2.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := c2.Get(ctx, "k"); err == nil {
		t.Fatal("expected connection error on use")
	}
}
