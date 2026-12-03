package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
)

func TestCancelledReadOnlyTxLeavesPoolWritable(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "ro.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	db.StdDB().SetMaxOpenConns(1)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `CREATE TABLE t (v INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		rctx, cancel := context.WithCancel(ctx)
		_ = nock.ReadOnlyTx(rctx, db, func(tx nock.Executor) error {
			if _, err := nock.Scalar[int](rctx, tx, nock.Raw("SELECT COUNT(*) FROM t")); err != nil {
				return err
			}
			cancel()
			waitTxDone(t, tx.(*nock.Transaction).StdTx())
			return rctx.Err()
		})
		cancel()
		if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err != nil {
			t.Fatalf("write after a cancelled ReadOnlyTx: %v", err)
		}
	}
	err = nock.ReadOnlyTx(ctx, db, func(tx nock.Executor) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO t VALUES (2)`)
		return err
	})
	if err == nil {
		t.Fatal("ReadOnlyTx allowed a write")
	}
}

// waitTxDone blocks until database/sql has rolled tx back for its cancelled
// context, the interleaving in which the connection used to keep
// PRAGMA query_only set.
func waitTxDone(t *testing.T, tx *sql.Tx) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := tx.ExecContext(context.Background(), "SELECT 1")
		if errors.Is(err, sql.ErrTxDone) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("transaction not rolled back after cancel: %v", err)
		}
		time.Sleep(time.Millisecond)
	}
}
