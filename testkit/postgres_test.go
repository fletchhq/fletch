package testkit_test

import (
	"context"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/testkit"
)

func TestPostgresClonesAreIsolated(t *testing.T) {
	ctx := context.Background()
	migs := fstest.MapFS{"0001_notes.sql": {Data: []byte(`CREATE TABLE notes (id SERIAL PRIMARY KEY, body TEXT NOT NULL); INSERT INTO notes (body) VALUES ('seed');`)}}
	a := testkit.Postgres(t, testkit.WithPostgresMigrations(migs))
	b := testkit.Postgres(t, testkit.WithPostgresMigrations(migs))
	if _, err := a.ExecContext(ctx, `INSERT INTO notes (body) VALUES ('only in a')`); err != nil {
		t.Fatal(err)
	}
	var na, nb int
	if err := a.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes`).Scan(&na); err != nil {
		t.Fatal(err)
	}
	if err := b.QueryRowContext(ctx, `SELECT COUNT(*) FROM notes`).Scan(&nb); err != nil {
		t.Fatal(err)
	}
	if na != 2 || nb != 1 {
		t.Fatalf("rows: a=%d b=%d, want 2 and 1", na, nb)
	}
	empty := testkit.Postgres(t)
	if err := empty.QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_tables WHERE tablename = 'notes'`).Scan(&na); err != nil || na != 0 {
		t.Fatalf("an unmigrated clone has notes: %d, %v", na, err)
	}
}
