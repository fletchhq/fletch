package river_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
	quiverriver "github.com/fletchhq/fletch/quiver/river"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	riverqueue "github.com/riverqueue/river"
)

func testPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		if ciEnabled() {
			t.Fatal("POSTGRES_DSN must be set in CI")
		}
		t.Skip("POSTGRES_DSN not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// freshSchema creates an empty schema dropped when t ends, so each queue
// starts from nothing and River migrates it from scratch.
func freshSchema(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var b [6]byte
	rand.Read(b[:])
	name := "quiver_rt_" + hex.EncodeToString(b[:])
	if _, err := pool.Exec(context.Background(), "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+name+" CASCADE"); err != nil {
			t.Errorf("drop schema: %v", err)
		}
	})
	return name
}

func newQueue(t *testing.T, pool *pgxpool.Pool, schema string, opts ...quiver.Option) *quiverriver.Queue {
	t.Helper()
	q, err := quiverriver.New(pool, quiverriver.WithSchema(schema), quiverriver.WithQuiverOptions(opts...))
	if err != nil {
		t.Fatal(err)
	}
	return q
}

func TestConformance(t *testing.T) {
	pool := testPool(t)
	quivertest.Run(t, func(t *testing.T, now quivertest.Clock) quiver.Queue {
		return newQueue(t, pool, freshSchema(t, pool), quiver.WithClock(now), quiver.WithPollInterval(5*time.Millisecond))
	})
}

func TestJobsAreRiverJobs(t *testing.T) {
	pool := testPool(t)
	schema := freshSchema(t, pool)
	q := newQueue(t, pool, schema)
	ctx := t.Context()
	if err := q.EnqueueRaw(ctx, "report.build", []byte(`{"id": 7}`), quiver.EnqueueOptions{MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}
	if err := q.EnqueueRaw(ctx, "blob", []byte{0xff, 0x00, 'x'}, quiver.EnqueueOptions{}); err != nil {
		t.Fatal(err)
	}

	client, ok := quiverriver.River(q)
	if !ok {
		t.Fatal("no River client")
	}
	res, err := client.JobList(ctx, riverqueue.NewJobListParams().Queues(quiverriver.DefaultQueue).Kinds("report.build"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Jobs) != 1 || res.Jobs[0].MaxAttempts != 3 || string(res.Jobs[0].EncodedArgs) != `{"id": 7}` {
		t.Fatalf("River sees %+v", res.Jobs)
	}

	native := rawKind{kind: "report.build"}
	if _, err := client.Insert(ctx, native, &riverqueue.InsertOpts{Queue: quiverriver.DefaultQueue}); err != nil {
		t.Fatal(err)
	}
	var reports, blobs []string
	q.HandleRaw("report.build", func(_ context.Context, j quiver.Job) error { reports = append(reports, string(j.Payload)); return nil })
	q.HandleRaw("blob", func(_ context.Context, j quiver.Job) error { blobs = append(blobs, string(j.Payload)); return nil })
	if n, err := q.RunDue(ctx); err != nil || n != 3 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	if len(reports) != 2 || reports[0] != `{"id": 7}` || reports[1] != `{"n": 1}` {
		t.Fatalf("reports = %q", reports)
	}
	if len(blobs) != 1 || blobs[0] != "\xff\x00x" {
		t.Fatalf("binary payload not restored: %q", blobs)
	}
	var left int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".river_job").Scan(&left); err != nil || left != 0 {
		t.Fatalf("acked jobs left behind: %d, %v", left, err)
	}
}

func TestInsertTxRollsBackWithAppTransaction(t *testing.T) {
	pool := testPool(t)
	q := newQueue(t, pool, freshSchema(t, pool))
	ctx := t.Context()
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	client, _ := quiverriver.River(q)
	for _, commit := range []bool{false, true} {
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := client.InsertTx(ctx, tx, rawKind{kind: "k"}, &riverqueue.InsertOpts{Queue: quiverriver.DefaultQueue}); err != nil {
				return err
			}
			if !commit {
				return errRollback
			}
			return nil
		})
		if err != nil && err != errRollback {
			t.Fatal(err)
		}
	}
	var calls int
	q.HandleRaw("k", func(context.Context, quiver.Job) error { calls++; return nil })
	if n, err := q.RunDue(ctx); err != nil || n != 1 || calls != 1 {
		t.Fatalf("n=%d calls=%d err=%v", n, calls, err)
	}
}

func TestBuriedJobIsDiscardedWithError(t *testing.T) {
	pool := testPool(t)
	q := newQueue(t, pool, freshSchema(t, pool))
	ctx := t.Context()
	q.HandleRaw("k", func(context.Context, quiver.Job) error { return errBoom })
	if err := q.EnqueueRaw(ctx, "k", nil, quiver.EnqueueOptions{MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	client, _ := quiverriver.River(q)
	res, err := client.JobList(ctx, riverqueue.NewJobListParams().Queues(quiverriver.DefaultQueue).States("discarded"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Jobs) != 1 || len(res.Jobs[0].Errors) != 1 || res.Jobs[0].Errors[0].Error != errBoom.Error() || res.Jobs[0].FinalizedAt == nil {
		t.Fatalf("discarded = %+v", res.Jobs)
	}
}

func TestPeriodicFiresOnceAcrossWorkers(t *testing.T) {
	pool := testPool(t)
	schema := freshSchema(t, pool)
	clk := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	var calls atomic.Int32
	var workers []*quiverriver.Queue
	for range 4 {
		q := newQueue(t, pool, schema, quiver.WithClock(clk.Now))
		if err := quiver.Every(q, "tick", quiver.Interval(time.Minute), func(context.Context) error { calls.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		workers = append(workers, q)
	}
	runAll := func() int {
		var wg sync.WaitGroup
		var handled atomic.Int32
		for _, q := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				n, err := q.RunDue(t.Context())
				if err != nil {
					t.Error(err)
				}
				handled.Add(int32(n))
			}()
		}
		wg.Wait()
		return int(handled.Load())
	}
	if n := runAll(); n != 0 {
		t.Fatalf("fired before due: %d", n)
	}
	for i := range 3 {
		clk.Advance(time.Minute)
		if n := runAll(); n != 1 {
			t.Fatalf("occurrence %d handled %d times", i, n)
		}
	}
	clk.Advance(time.Hour)
	if n := runAll(); n != 1 {
		t.Fatalf("missed occurrences replayed: %d", n)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls = %d, want 4", calls.Load())
	}
}

func TestMigrationsAreIdempotent(t *testing.T) {
	pool := testPool(t)
	schema := freshSchema(t, pool)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := newQueue(t, pool, schema).Start(t.Context()); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	q := newQueue(t, pool, schema)
	for range 2 {
		if err := q.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var versions int
	if err := pool.QueryRow(t.Context(), "SELECT count(*) FROM "+schema+".river_migration").Scan(&versions); err != nil || versions == 0 {
		t.Fatalf("river_migration rows = %d, %v", versions, err)
	}

	skip, err := quiverriver.New(pool, quiverriver.WithSchema(schema), quiverriver.WithoutMigrations(), quiverriver.WithSchedulesTable("other_sched"))
	if err != nil {
		t.Fatal(err)
	}
	if err := skip.EnqueueRaw(t.Context(), "k", nil, quiver.EnqueueOptions{}); err != nil {
		t.Fatalf("queue without migrations on a migrated schema: %v", err)
	}
}

func TestWithoutMigrationsNeedsRiverSchema(t *testing.T) {
	pool := testPool(t)
	q, err := quiverriver.New(pool, quiverriver.WithSchema(freshSchema(t, pool)), quiverriver.WithoutMigrations())
	if err != nil {
		t.Fatal(err)
	}
	if err := q.EnqueueRaw(t.Context(), "k", nil, quiver.EnqueueOptions{}); err == nil {
		t.Fatal("enqueue succeeded with no river_job table")
	}
}

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type rawKind struct{ kind string }

func (r rawKind) Kind() string                 { return r.kind }
func (r rawKind) MarshalJSON() ([]byte, error) { return []byte(`{"n":1}`), nil }

type testErr string

func (e testErr) Error() string { return string(e) }

const (
	errRollback = testErr("rollback")
	errBoom     = testErr("boom")
)

func ciEnabled() bool {
	ci := os.Getenv("CI")
	return strings.EqualFold(ci, "true") || ci == "1"
}
