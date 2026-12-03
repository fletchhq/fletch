package testkit_test

import (
	"context"
	"errors"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/testkit"
)

func TestNockAndEnqueueTxShareTheTestDatabase(t *testing.T) {
	ctx := context.Background()
	tk := testkit.New(t, testkit.WithMigrations(migrations))
	if tk.Nock == nil || tk.Nock.StdDB() != tk.DB.DB {
		t.Fatal("TK.Nock must wrap TK.DB")
	}
	var ran []string
	quiver.Handle(tk.Quiver, func(ctx context.Context, job *quiver.Job[welcome]) error {
		ran = append(ran, job.Args.To)
		return nil
	})

	enqueueIn := func(to string, commit bool) {
		t.Helper()
		tx, err := tk.Nock.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO notes (body) VALUES (?)`, to); err != nil {
			t.Fatal(err)
		}
		if _, err := quiver.EnqueueTx(ctx, tk.Quiver, tx, welcome{To: to}); err != nil {
			t.Fatalf("EnqueueTx: %v", err)
		}
		if commit {
			err = tx.Commit()
		} else {
			err = tx.Rollback()
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	enqueueIn("kept", true)
	enqueueIn("rolled back", false)

	if n := tk.Jobs.RunDue(ctx); n != 1 || len(ran) != 1 || ran[0] != "kept" {
		t.Fatalf("RunDue = %d, ran %v", n, ran)
	}
	var notes int
	if err := tk.DB.QueryRowContext(ctx, `SELECT count(*) FROM notes`).Scan(&notes); err != nil || notes != 1 {
		t.Errorf("notes = %d, %v", notes, err)
	}
}

func TestNockIsNilWithoutADatabase(t *testing.T) {
	tk := testkit.New(t)
	if tk.Nock != nil {
		t.Error("Nock without migrations")
	}
	_, err := quiver.EnqueueTx(context.Background(), tk.Quiver, nil, welcome{To: "x"})
	if !errors.Is(err, quiver.ErrNoTx) {
		t.Errorf("EnqueueTx without a tx = %v", err)
	}
}

func TestNewForHandsOverNock(t *testing.T) {
	var got *nock.Database
	testkit.NewFor(t, func(d testkit.Deps) (*fletch.App, error) {
		got = d.Nock
		return fletch.New(d.Options()...), nil
	}, testkit.WithMigrations(migrations))
	if got == nil {
		t.Error("Deps.Nock is nil")
	}
}

func TestWithMigrationsAppliesOnlyTheUpSectionOfNockMigrations(t *testing.T) {
	nockMigrations := fstest.MapFS{
		"20261201000000_notes.sql": {Data: []byte("-- +fletch up\nCREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL);\n\n-- +fletch down\nDROP TABLE notes;\n")},
		"snapshot.json":            {Data: []byte(`{"tables":[]}`)},
	}
	tk := testkit.New(t, testkit.WithMigrations(nockMigrations))
	if _, err := tk.DB.ExecContext(context.Background(), `INSERT INTO notes (body) VALUES ('x')`); err != nil {
		t.Fatalf("the up section did not leave the table: %v", err)
	}
}

func TestNockMapsConstraintErrors(t *testing.T) {
	tk := testkit.New(t, testkit.WithMigrations(fstest.MapFS{"001_u.sql": {Data: []byte(`CREATE TABLE u (email TEXT UNIQUE);`)}}))
	ctx := context.Background()
	if _, err := tk.Nock.ExecContext(ctx, `INSERT INTO u VALUES ('a')`); err != nil {
		t.Fatal(err)
	}
	if _, err := tk.Nock.ExecContext(ctx, `INSERT INTO u VALUES ('a')`); !errors.Is(err, nock.ErrUniqueViolation) {
		t.Errorf("duplicate insert = %v", err)
	}
}
