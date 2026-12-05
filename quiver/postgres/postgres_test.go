package postgres_test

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

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/postgres"
	"github.com/fletchhq/fletch/quiver/quivertest"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

func dsn(t *testing.T) string {
	t.Helper()

	for _, k := range []string{"FLETCH_TEST_POSTGRES_DSN", "POSTGRES_DSN"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	if os.Getenv("CI") != "" {
		t.Fatal("POSTGRES_DSN must be set in CI")
	}
	t.Skip("set FLETCH_TEST_POSTGRES_DSN to run against a real Postgres")
	return ""
}

var (
	poolOnce sync.Once
	shared   *pgxpool.Pool
	poolErr  error
)

func pool(t *testing.T) *pgxpool.Pool {
	t.Helper()

	url := dsn(t)
	poolOnce.Do(func() {
		cfg, err := pgxpool.ParseConfig(url)
		if err != nil {
			poolErr = err
			return
		}
		cfg.MaxConns = 32
		shared, poolErr = pgxpool.NewWithConfig(context.Background(), cfg)
	})
	if poolErr != nil {
		t.Fatal(poolErr)
	}
	return shared
}

// schema creates a schema of the test's own and drops it afterwards.
func schema(t *testing.T, p *pgxpool.Pool) string {
	t.Helper()

	var b [6]byte
	rand.Read(b[:])
	name := "qt_" + hex.EncodeToString(b[:])
	if _, err := p.Exec(t.Context(), `CREATE SCHEMA `+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = p.Exec(context.Background(), `DROP SCHEMA `+name+` CASCADE`) })
	return name
}

func newDriver(t *testing.T) *postgres.Driver {
	t.Helper()

	p := pool(t)
	d, err := postgres.New(p, postgres.WithSchema(schema(t, p)))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestDriverContract(t *testing.T) {
	p := pool(t)
	quivertest.RunDriverSuite(t, func(t *testing.T, _ func() time.Time) quiver.Driver {
		t.Helper()
		return newDriver(t)
	},
		quivertest.WithTx(func(t *testing.T, _ quiver.Driver) (any, func() error, func() error) {
			t.Helper()

			tx, err := p.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			return tx, func() error { return tx.Commit(context.Background()) }, func() error { return tx.Rollback(context.Background()) }
		}))
}

type kJob struct {
	N int `json:"n"`
}

func (kJob) Kind() string { return "k" }

// TestEnqueueTxAcceptsEveryTxType commits a job through pgx, database/sql,
// and nock transactions, and rolls one back through each.
func TestEnqueueTxAcceptsEveryTxType(t *testing.T) {
	ctx := t.Context()
	p := pool(t)
	d := newDriver(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	q := quiver.New(d)
	db := stdlib.OpenDBFromPool(p)
	defer db.Close()
	ndb := nock.Wrap(db, nock.Postgres)
	type txn struct {
		name  string
		begin func() (any, func() error, func() error)
	}
	for _, tt := range []txn{
		{"pgx", func() (any, func() error, func() error) {
			tx, err := p.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return tx, func() error { return tx.Commit(ctx) }, func() error { return tx.Rollback(ctx) }
		}},
		{"database/sql", func() (any, func() error, func() error) {
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			return tx, tx.Commit, tx.Rollback
		}},
		{"nock", func() (any, func() error, func() error) {
			tx, err := ndb.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			return tx, tx.Commit, tx.Rollback
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tx, _, rollback := tt.begin()
			if _, err := quiver.EnqueueTx(ctx, q, tx, kJob{1}, quiver.Unique(tt.name+"-rolled-back")); err != nil {
				t.Fatal(err)
			}
			if err := rollback(); err != nil {
				t.Fatal(err)
			}
			tx, commit, _ := tt.begin()
			id, err := quiver.EnqueueTx(ctx, q, tx, kJob{2}, quiver.Tags(tt.name))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.GetJob(ctx, id); err != quiver.ErrJobNotFound {
				t.Fatalf("visible before commit: %v", err)
			}
			if err := commit(); err != nil {
				t.Fatal(err)
			}
			j, err := d.GetJob(ctx, id)
			if err != nil || j.Tags[0] != tt.name || string(j.Payload) != `{"n": 2}` {
				t.Fatalf("job = %+v, %v", j, err)
			}
		})
	}
	jobs, _ := d.ListJobs(ctx, quiver.JobFilter{})
	if len(jobs) != 3 {
		t.Fatalf("stored %d jobs, want the 3 committed", len(jobs))
	}
}

// TestNotifyWakesOtherWorkers enqueues from one queue and expects another
// queue's idle Run, polling hourly, to pick the job up at once.
func TestNotifyWakesOtherWorkers(t *testing.T) {
	ctx := t.Context()
	d := newDriver(t)
	if err := d.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	worker := quiver.New(d, quiver.WithPollInterval(time.Hour))
	got := make(chan time.Time, 2)
	quiver.Handle(worker, func(context.Context, *quiver.Job[kJob]) error { got <- time.Now(); return nil })
	runCtx, cancel := context.WithCancel(ctx)
	ran := make(chan error, 1)
	go func() { ran <- worker.Run(runCtx) }()
	time.Sleep(200 * time.Millisecond)

	producer := quiver.New(d)
	start := time.Now()
	if _, err := quiver.Enqueue(ctx, producer, kJob{}); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-got:
		t.Logf("NOTIFY wake latency %v", at.Sub(start))
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not wake on NOTIFY")
	}
	tx, err := pool(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := quiver.EnqueueTx(ctx, producer, tx, kJob{}); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not wake on a transactional enqueue's NOTIFY")
	}
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
}

// TestSkipLockedDeliversEachJobOnce runs two queues of eight workers each
// against 300 jobs.
func TestSkipLockedDeliversEachJobOnce(t *testing.T) {
	ctx := t.Context()
	d := newDriver(t)
	var mu sync.Mutex
	seen := map[int]int{}
	var done atomic.Int32
	all := make(chan struct{})
	const n = 300
	var queues []quiver.Queue
	for range 2 {
		q := quiver.New(d, quiver.WithConcurrency(8), quiver.WithPollInterval(10*time.Millisecond))
		quiver.Handle(q, func(_ context.Context, j *quiver.Job[kJob]) error {
			mu.Lock()
			seen[j.Args.N]++
			mu.Unlock()
			if done.Add(1) == n {
				close(all)
			}
			return nil
		})
		queues = append(queues, q)
	}
	var items []quiver.EnqueueItem
	for i := range n {
		items = append(items, quiver.NewEnqueueItem(kJob{i}))
	}
	if _, err := quiver.EnqueueMany(ctx, queues[0], items...); err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for _, q := range queues {
		wg.Go(func() { _ = q.Run(runCtx) })
	}
	select {
	case <-all:
	case <-time.After(30 * time.Second):
		t.Fatalf("handled %d of %d", done.Load(), n)
	}
	cancel()
	wg.Wait()
	for i := range n {
		if seen[i] != 1 {
			t.Fatalf("job %d ran %d times", i, seen[i])
		}
	}
}

func TestMigrateIsIdempotentAndConcurrent(t *testing.T) {
	ctx := t.Context()
	d := newDriver(t)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Go(func() { errs <- d.Migrate(ctx) })
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestSchemaSQLAndOptions(t *testing.T) {
	ddl := postgres.SchemaSQL()
	for _, want := range []string{
		"CREATE TABLE IF NOT EXISTS quiver_jobs", "payload jsonb NOT NULL",
		"CREATE UNIQUE INDEX IF NOT EXISTS quiver_jobs_unique_live ON quiver_jobs (unique_key) WHERE unique_key IS NOT NULL AND state IN ('pending', 'running')",
		"CREATE TABLE IF NOT EXISTS quiver_queues", "CREATE TABLE IF NOT EXISTS quiver_schedules (name text PRIMARY KEY, spec text NOT NULL, next_run bigint NOT NULL)",
	} {
		if !strings.Contains(ddl, want) {
			t.Errorf("SchemaSQL lacks %q", want)
		}
	}
	if _, err := postgres.New(nil); err == nil {
		t.Error("nil pool accepted")
	}
	p := &pgxpool.Pool{}
	if _, err := postgres.New(p, postgres.WithSchema("bad name")); err == nil {
		t.Error("unsafe schema accepted")
	}
	d, err := postgres.New(p, postgres.WithSchema("jobs"))
	if err != nil {
		t.Fatal(err)
	}
	desc := quiver.New(d).Describe()
	if desc.Provider != "quiver.postgres" || desc.Settings["jobs_table"] != "jobs.quiver_jobs" ||
		desc.Settings["notify_channel"] != "jobs.quiver_jobs" || strings.Join(desc.Capabilities, ",") != "tx,unique,schedule,admin" {
		t.Fatalf("describe = %+v", desc)
	}
	if _, err := quiver.EnqueueTx(t.Context(), quiver.New(d), "not a tx", kJob{}); err != quiver.ErrNoTx {
		t.Fatalf("EnqueueTx with a string = %v, want ErrNoTx before any I/O", err)
	}
}

// TestFirstEnqueueTxOnSingleConnectionPool makes EnqueueTx a fresh driver's
// first operation while the caller's transaction holds the pool's only
// connection, so creating the tables must not need a second one.
func TestFirstEnqueueTxOnSingleConnectionPool(t *testing.T) {
	cfg, err := pgxpool.ParseConfig(dsn(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for _, commit := range []bool{false, true} {
		d, err := postgres.New(one, postgres.WithSchema(schema(t, pool(t))))
		if err != nil {
			t.Fatal(err)
		}
		q := quiver.New(d)
		tx, err := one.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(context.Background())
		id, err := quiver.EnqueueTx(ctx, q, tx, kJob{1})
		if err != nil {
			t.Fatalf("first EnqueueTx (commit=%v): %v", commit, err)
		}
		if _, err := quiver.EnqueueTx(ctx, q, tx, kJob{2}, quiver.Unique("one-conn")); err != nil {
			t.Fatalf("second EnqueueTx in the same tx: %v", err)
		}
		if !commit {
			if err := tx.Rollback(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := quiver.Enqueue(ctx, q, kJob{3}); err != nil {
				t.Fatalf("Enqueue after the creating tx rolled back: %v", err)
			}
			continue
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := d.GetJob(ctx, id); err != nil {
			t.Fatalf("committed job: %v", err)
		}
	}
}
