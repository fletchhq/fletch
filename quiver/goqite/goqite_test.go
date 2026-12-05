package goqite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/goqite"
	"github.com/fletchhq/fletch/quiver/sqlite"
	_ "modernc.org/sqlite"
)

func TestDelegatesToSQLite(t *testing.T) {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "q.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })

	d := goqite.NewDriver(db)
	var _ *sqlite.Driver = d
	if p := d.Describe().Provider; p != "quiver.sqlite" {
		t.Fatalf("provider = %q, want quiver.sqlite", p)
	}

	q := goqite.New(db, quiver.WithConcurrency(1))
	var ran int
	q.HandleRaw("legacy", func(_ context.Context, _ *quiver.RawJob) error { ran++; return nil })
	if _, err := q.EnqueueRaw(t.Context(), quiver.EnqueueItem{Kind: "legacy", Payload: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(t.Context()); err != nil || n != 1 || ran != 1 {
		t.Fatalf("RunDue = %d, %v, ran %d; want 1, nil, 1", n, err, ran)
	}
}
