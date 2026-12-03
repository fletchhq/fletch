package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
)

func TestFailedMigrationCommitDoesNotLeaveTxOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "m.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.StdDB().SetMaxOpenConns(1)
	fsys := fstest.MapFS{
		"20261202090000_orphan.sql": {Data: []byte("-- +fletch up\n" +
			"CREATE TABLE parents (id INTEGER PRIMARY KEY);\n" +
			"CREATE TABLE children (parent_id INTEGER REFERENCES parents(id) DEFERRABLE INITIALLY DEFERRED);\n" +
			"INSERT INTO children VALUES (42);\n\n-- +fletch down\nDROP TABLE children;\nDROP TABLE parents;\n")},
	}
	if _, err := db.Migrator(fsys).Up(ctx); err == nil {
		t.Fatal("Up committed a deferred foreign key violation")
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE after_failure (v INTEGER)`); err != nil {
		t.Fatalf("write after failed migration: %v", err)
	}

	other, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	tables := func(name string) int64 {
		t.Helper()
		n, err := nock.Scalar[int64](ctx, other, nock.Raw(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if tables("after_failure") != 1 {
		t.Fatal("a later write landed in the failed migration's still-open transaction")
	}
	if tables("children") != 0 {
		t.Fatal("failed migration's tables are visible")
	}
}
