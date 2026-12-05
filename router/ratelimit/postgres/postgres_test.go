package postgres

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type fakeRow struct {
	count int64
	ttl   float64
	err   error
}

func (r fakeRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	*dest[0].(*int64) = r.count
	*dest[1].(*float64) = r.ttl
	return nil
}

type fakeDB struct {
	row  fakeRow
	args []any
}

func (f *fakeDB) QueryRow(_ context.Context, _ string, args ...any) pgx.Row {
	f.args = args
	return f.row
}
func (f *fakeDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.NewCommandTag("DELETE 3"), nil
}

func TestResultMapping(t *testing.T) {
	db := &fakeDB{row: fakeRow{count: 2, ttl: 1500}}
	s := New(db)
	r, err := s.Allow(context.Background(), "k", 3, time.Minute)
	if err != nil || !r.Allowed || r.Remaining != 1 || r.Limit != 3 || r.RetryAfter != 0 {
		t.Fatalf("%+v %v", r, err)
	}
	if db.args[0] != "k" || db.args[1] != int64(60000) {
		t.Fatalf("args %v", db.args)
	}
	db.row = fakeRow{count: 4, ttl: 2500}
	r, _ = s.Allow(context.Background(), "k", 3, time.Minute)
	if r.Allowed || r.Remaining != 0 || r.RetryAfter != 2500*time.Millisecond {
		t.Fatalf("%+v", r)
	}
	db.row = fakeRow{count: 3, ttl: 10}
	if r, _ = s.Allow(context.Background(), "k", 3, time.Minute); !r.Allowed || r.Remaining != 0 {
		t.Fatalf("the limit-th request is allowed: %+v", r)
	}
	db.row = fakeRow{err: errors.New("conn refused")}
	if _, err = s.Allow(context.Background(), "k", 3, time.Minute); err == nil {
		t.Fatal("expected error")
	}
	if _, err = s.Allow(context.Background(), "k", 0, time.Minute); err == nil {
		t.Fatal("expected error")
	}
	if n, err := s.Sweep(context.Background()); err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
}

func TestSchemaSQL(t *testing.T) {
	if q := SchemaSQL(); !strings.Contains(q, "fletch_ratelimits") || !strings.Contains(q, "IF NOT EXISTS") {
		t.Fatal(q)
	}
}

func livePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("FLETCH_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLETCH_TEST_POSTGRES_DSN to run against a real Postgres")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if _, err := pool.Exec(context.Background(), SchemaSQL()); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `TRUNCATE fletch_ratelimits`); err != nil {
		t.Fatal(err)
	}
	return pool
}

func TestLiveLimitsAndResets(t *testing.T) {
	pool := livePool(t)
	s := New(pool)
	ctx := context.Background()
	for i := 1; i <= 2; i++ {
		r, err := s.Allow(ctx, "k", 2, 700*time.Millisecond)
		if err != nil || !r.Allowed || r.Remaining != 2-i {
			t.Fatalf("call %d: %+v %v", i, r, err)
		}
	}
	r, err := s.Allow(ctx, "k", 2, 700*time.Millisecond)
	if err != nil || r.Allowed || r.RetryAfter <= 0 || r.RetryAfter > 700*time.Millisecond {
		t.Fatalf("%+v %v", r, err)
	}
	if r, _ := s.Allow(ctx, "other", 2, time.Minute); !r.Allowed {
		t.Fatal("keys must be independent")
	}
	time.Sleep(800 * time.Millisecond)
	if r, _ := s.Allow(ctx, "k", 2, time.Minute); !r.Allowed || r.Remaining != 1 {
		t.Fatalf("window did not reset: %+v", r)
	}
	time.Sleep(10 * time.Millisecond)
}

func TestLiveConcurrentAllowIsAtomic(t *testing.T) {
	pool := livePool(t)
	s := New(pool)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if r, err := s.Allow(context.Background(), "hot", 7, time.Minute); err == nil && r.Allowed {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 7 {
		t.Fatalf("allowed %d, want exactly 7", allowed.Load())
	}
}

func TestLiveSweep(t *testing.T) {
	pool := livePool(t)
	s := New(pool)
	ctx := context.Background()
	_, _ = s.Allow(ctx, "short", 1, 50*time.Millisecond)
	_, _ = s.Allow(ctx, "long", 1, time.Hour)
	time.Sleep(120 * time.Millisecond)
	n, err := s.Sweep(ctx)
	if err != nil || n != 1 {
		t.Fatalf("swept %d %v", n, err)
	}
}
