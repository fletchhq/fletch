package goqite_test

import (
	"context"
	"database/sql"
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
