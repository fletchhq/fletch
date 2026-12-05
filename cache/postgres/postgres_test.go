package postgres_test

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/cache/cachetest"
	"github.com/fletchhq/fletch/cache/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("FLETCH_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLETCH_TEST_POSTGRES_DSN to run against a real Postgres")
	}
	p, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	for i := 0; i < 2; i++ {
		if _, err := p.Exec(context.Background(), postgres.SchemaSQL()); err != nil {
			t.Fatalf("schema run %d: %v", i+1, err)
		}
	}
	return p
}

var prefixSeq atomic.Int64

func TestConformance(t *testing.T) {
	p := pool(t)
	cachetest.Run(t, func(t *testing.T, now func() time.Time) cache.Cache {
		t.Helper()

		prefix := "t" + time.Now().Format("150405.000000") + "-" + string(rune('a'+prefixSeq.Add(1)%26)) + ":"
		t.Cleanup(func() { _, _ = p.Exec(context.Background(), `DELETE FROM fletch_cache WHERE key LIKE $1`, prefix+"%") })
		return postgres.New(p, postgres.Prefix(prefix), postgres.Clock(now))
	})
}

func TestSweepAndPrefixIsolation(t *testing.T) {
	p := pool(t)
	ctx := context.Background()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := postgres.Clock(func() time.Time { return now })
	a := postgres.New(p, postgres.Prefix("sw-a:"), clock)
	b := postgres.New(p, postgres.Prefix("sw-b:"), clock)
	t.Cleanup(func() { _, _ = p.Exec(ctx, `DELETE FROM fletch_cache WHERE key LIKE 'sw-%'`) })
	_ = a.Set(ctx, "k", []byte("a"), time.Minute)
	_ = b.Set(ctx, "k", []byte("b"), time.Hour)
	_ = a.Set(ctx, "forever", []byte("f"), 0)
	if v, _, _ := b.Get(ctx, "k"); string(v) != "b" {
		t.Fatalf("prefixes collide: %q", v)
	}
	now = now.Add(2 * time.Minute)
	n, err := a.Sweep(ctx)
	if err != nil || n < 1 {
		t.Fatalf("swept %d %v", n, err)
	}
	var left int
	_ = p.QueryRow(ctx, `SELECT count(*) FROM fletch_cache WHERE key = 'sw-a:k'`).Scan(&left)
	if left != 0 {
		t.Fatal("expired row survived the sweep")
	}
	if _, ok, _ := a.Get(ctx, "forever"); !ok {
		t.Fatal("sweep removed a non-expiring entry")
	}
	if v, ok, _ := b.Get(ctx, "k"); !ok || string(v) != "b" {
		t.Fatal("sweep removed a live entry")
	}
}

func TestErrorsAreWrapped(t *testing.T) {
	p, err := pgxpool.New(context.Background(), "postgres://u:p@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c := postgres.New(p)
	if _, _, err := c.Get(context.Background(), "k"); err == nil || !strings.HasPrefix(err.Error(), "cache/postgres:") {
		t.Fatalf("%v", err)
	}
	if err := c.Set(context.Background(), "k", nil, 0); err == nil {
		t.Fatal("expected error")
	}
	if err := c.Delete(context.Background(), "k"); err == nil {
		t.Fatal("expected error")
	}
	if _, err := c.Sweep(context.Background()); err == nil {
		t.Fatal("expected error")
	}
}

func TestDescribe(t *testing.T) {
	d := postgres.New(nil, postgres.Prefix("x:")).Describe()
	if d.Provider != "cache.postgres" || d.Settings["prefix"] != "x:" || d.Settings["table"] != "fletch_cache" {
		t.Fatalf("%+v", d)
	}
}
