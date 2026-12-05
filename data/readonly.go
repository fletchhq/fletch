package data

import (
	"context"
	"database/sql"
	"fmt"
)

// Dialect selects how a transaction is made read-only.
type Dialect string

// The dialects ReadOnlyTx supports.
const (
	SQLite   Dialect = "sqlite"
	Postgres Dialect = "postgres"
)

// ReadOnlyTx runs fn in a transaction that cannot write. On SQLite it pins a
// connection and sets PRAGMA query_only for the duration; on Postgres it
// issues SET TRANSACTION READ ONLY. The transaction commits when fn returns
// nil and rolls back otherwise.
func ReadOnlyTx(ctx context.Context, db *sql.DB, dialect Dialect, fn func(ctx context.Context, tx *sql.Tx) error) (err error) {
	switch dialect {
	case SQLite:
		return readOnlySQLite(ctx, db, fn)
	case Postgres:
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "SET TRANSACTION READ ONLY"); err != nil {
			tx.Rollback()
			return err
		}
		return finish(ctx, tx, fn)
	default:
		return fmt.Errorf("data: unknown dialect %q", dialect)
	}
}

func readOnlySQLite(ctx context.Context, db *sql.DB, fn func(context.Context, *sql.Tx) error) (err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var prior int
	if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&prior); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
		return err
	}
	defer func() {
		_, rerr := conn.ExecContext(context.WithoutCancel(ctx), fmt.Sprintf("PRAGMA query_only = %d", prior))
		if err == nil {
			err = rerr
		}
	}()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	return finish(ctx, tx, fn)
}

func finish(ctx context.Context, tx *sql.Tx, fn func(context.Context, *sql.Tx) error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			tx.Rollback()
			panic(r)
		}
	}()
	if err := fn(ctx, tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}
