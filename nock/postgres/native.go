package postgres

import (
	"context"
	"database/sql"
	"errors"

	"github.com/fletchhq/fletch/nock"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// querier is what DB needs from a pool or an acquired connection.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults
}

// acquire returns where to run a statement on pool and a function that
// gives the connection back. With an acquire timeout it waits for a
// connection at most that long, as the database/sql view does.
func (d *DB) acquire(ctx context.Context, pool *pgxpool.Pool) (querier, func(), error) {
	if d.acquireTimeout <= 0 {
		return pool, func() {}, nil
	}
	actx, cancel := context.WithTimeout(ctx, d.acquireTimeout)
	defer cancel()
	conn, err := pool.Acquire(actx)
	if err != nil {
		return nil, nil, err
	}
	return conn, conn.Release, nil
}

func (d *DB) readPool(ctx context.Context, query string) *pgxpool.Pool {
	if d.replica != nil && nock.ReadsFromReplica(ctx, query) {
		return d.replica
	}
	return d.pool
}

// QueryRows implements nock.RowsQuerier on the pgx pool, so nock.All, One,
// Scalar, and Preload skip database/sql. Plain reads go to the replica as
// with QueryContext. Rows scan with pgx's own type conversions.
func (d *DB) QueryRows(ctx context.Context, query string, args []any, fn func(nock.RowScanner) error) error {
	q, release, err := d.acquire(ctx, d.readPool(ctx, query))
	if err != nil {
		return d.NormalizeError(err)
	}
	defer release()
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return d.NormalizeError(err)
	}
	defer rows.Close()
	s := &rowScanner{rows: rows}
	for rows.Next() {
		if err := fn(s); err != nil {
			return err
		}
	}
	rows.Close()
	return d.NormalizeError(rows.Err())
}

// ExecContext runs a statement that returns no rows on the pgx pool. The
// result's LastInsertId is not supported, as with database/sql over pgx;
// use RETURNING.
func (d *DB) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	q, release, err := d.acquire(ctx, d.pool)
	if err != nil {
		return nil, d.NormalizeError(err)
	}
	defer release()
	tag, err := q.Exec(ctx, query, args...)
	if err != nil {
		return nil, d.NormalizeError(err)
	}
	return execResult(tag.RowsAffected()), nil
}

type execResult int64

func (r execResult) LastInsertId() (int64, error) {
	return 0, errors.New("postgres: LastInsertId is not supported; use RETURNING")
}

func (r execResult) RowsAffected() (int64, error) { return int64(r), nil }

// RunBatch implements nock.BatchRunner: it pipelines the statements on one
// pool connection with pgx.Batch, so n queries cost one round trip. It
// runs outside a transaction, on the primary.
func (d *DB) RunBatch(ctx context.Context, stmts []nock.BatchStatement) error {
	var b pgx.Batch
	for _, st := range stmts {
		b.Queue(st.SQL, st.Args...)
	}
	q, release, err := d.acquire(ctx, d.pool)
	if err != nil {
		return d.NormalizeError(err)
	}
	defer release()
	br := q.SendBatch(ctx, &b)
	for _, st := range stmts {
		if err := scanBatch(br, st); err != nil {
			br.Close()
			return d.NormalizeError(err)
		}
	}
	return d.NormalizeError(br.Close())
}

func scanBatch(br pgx.BatchResults, st nock.BatchStatement) error {
	rows, err := br.Query()
	if err != nil {
		return err
	}
	defer rows.Close()
	s := &rowScanner{rows: rows}
	for rows.Next() {
		if err := st.Scan(s); err != nil {
			return err
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if st.Done != nil {
		return st.Done()
	}
	return nil
}

// rowScanner is a nock.RowScanner over pgx rows.
type rowScanner struct {
	rows pgx.Rows
	cols []string
}

func (s *rowScanner) Columns() ([]string, error) {
	if s.cols == nil {
		fds := s.rows.FieldDescriptions()
		s.cols = make([]string, len(fds))
		for i, fd := range fds {
			s.cols[i] = fd.Name
		}
	}
	return s.cols, nil
}

func (s *rowScanner) Scan(dest ...any) error { return s.rows.Scan(dest...) }
