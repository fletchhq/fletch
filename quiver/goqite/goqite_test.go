package goqite_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/goqite"
	"github.com/fletchhq/fletch/quiver/quivertest"
	_ "modernc.org/sqlite"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "q.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestConformance(t *testing.T) {
	quivertest.Run(t, func(t *testing.T, now quivertest.Clock) quiver.Queue {
		return goqite.New(openDB(t), quiver.WithClock(now), quiver.WithPollInterval(5*time.Millisecond))
	})
}

func TestLazySchemaAndCustomTables(t *testing.T) {
	db := openDB(t)
	q := goqite.NewWithTables(db, "my_jobs", "my_sched")
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name LIKE 'my_%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("constructor created tables: n=%d err=%v", n, err)
	}
	if err := q.EnqueueRaw(t.Context(), "k", []byte("x"), quiver.EnqueueOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM my_jobs`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	d := q.Describe()
	if d.Provider != "quiver.goqite" || d.Settings["jobs_table"] != "my_jobs" {
		t.Fatalf("%+v", d)
	}
}

func TestBadConfig(t *testing.T) {
	if err := goqite.New(nil).EnqueueRaw(t.Context(), "k", nil, quiver.EnqueueOptions{}); err == nil {
		t.Fatal("nil db accepted")
	}
	if err := goqite.NewWithTables(openDB(t), "a b", "c").EnqueueRaw(t.Context(), "k", nil, quiver.EnqueueOptions{}); err == nil {
		t.Fatal("unsafe table name accepted")
	}
}

func TestJobsSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "q.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		return db
	}
	db := open()
	if err := goqite.New(db).EnqueueRaw(t.Context(), "k", []byte("persist"), quiver.EnqueueOptions{}); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	defer db.Close()
	q := goqite.New(db)
	var got string
	q.HandleRaw("k", func(_ context.Context, j quiver.Job) error { got = string(j.Payload); return nil })
	if n, err := q.RunDue(t.Context()); err != nil || n != 1 || got != "persist" {
		t.Fatalf("n=%d err=%v got=%q", n, err, got)
	}
}

type flakyArgs struct{ N int }

func (flakyArgs) Kind() string { return "flaky" }

func TestManager(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	q := goqite.New(openDB(t), quiver.WithClock(func() time.Time { return now }))
	m := q.(quiver.Manager)
	fail := true
	quiver.Handle(q, func(_ context.Context, a flakyArgs) error {
		if fail {
			return errors.New("boom")
		}
		return nil
	})
	quiver.Enqueue(ctx, q, flakyArgs{N: 1}, quiver.MaxAttempts(1))
	quiver.Enqueue(ctx, q, flakyArgs{N: 2}, quiver.In(time.Hour))
	if err := quiver.Every(q, "tick", quiver.Interval(time.Minute), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	failed, err := m.Jobs(ctx, quiver.JobQuery{State: quiver.JobFailed})
	if err != nil || len(failed) != 1 || failed[0].Error != "boom" || string(failed[0].Payload) != `{"N":1}` {
		t.Fatalf("failed = %+v, %v", failed, err)
	}
	counts, _ := m.JobCounts(ctx)
	if counts[quiver.JobPending] != 1 || counts[quiver.JobFailed] != 1 {
		t.Errorf("counts = %v", counts)
	}
	states, _ := m.ScheduleStates(ctx)
	if len(states) != 1 || !states[0].Next.Equal(now.Add(time.Minute)) {
		t.Errorf("schedules = %+v", states)
	}
	fail = false
	if err := m.Retry(ctx, failed[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Retry(ctx, failed[0].ID); !errors.Is(err, quiver.ErrJobNotFound) {
		t.Errorf("second Retry = %v", err)
	}
	if n, _ := q.RunDue(ctx); n != 1 {
		t.Errorf("RunDue after Retry = %d", n)
	}
	if err := m.RunScheduleNow(ctx, "tick"); err != nil {
		t.Fatal(err)
	}
	pending, _ := m.Jobs(ctx, quiver.JobQuery{State: quiver.JobPending, Kind: "flaky"})
	if len(pending) != 1 {
		t.Fatalf("pending flaky = %+v", pending)
	}
	if err := m.Delete(ctx, pending[0].ID); err != nil {
		t.Fatal(err)
	}
	if n, err := m.Purge(ctx, "", ""); n != 1 || err != nil {
		t.Errorf("Purge = %d, %v; want the manual tick run", n, err)
	}
}
