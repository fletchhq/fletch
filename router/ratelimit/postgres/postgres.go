// Package postgres is a ratelimit.Store that counts requests in a Postgres
// table, so every app instance shares one set of limits without Redis. Each
// Allow is one atomic upsert, and window timing uses the database clock so
// instances with skewed clocks agree.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fletchhq/fletch/router/ratelimit"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SchemaSQL returns the DDL for the counter table. Run it once, for example
// from a migration. It is safe to run again.
func SchemaSQL() string {
	return `CREATE TABLE IF NOT EXISTS fletch_ratelimits (
    key      text        PRIMARY KEY,
    count    bigint      NOT NULL,
    reset_at timestamptz NOT NULL
);
CREATE INDEX IF NOT EXISTS fletch_ratelimits_reset_at_idx ON fletch_ratelimits (reset_at);
`
}

// DB is the subset of *pgxpool.Pool (and pgx.Conn, pgx.Tx) the store uses.
type DB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Store is a Postgres-backed ratelimit.Store.
type Store struct {
	db  DB
	now func() time.Time
}

var _ ratelimit.Store = (*Store)(nil)

// New returns a Store over db, usually a *pgxpool.Pool. It does no I/O.
func New(db DB) *Store { return &Store{db: db, now: time.Now} }

// The counter always increments, including past the limit, so one statement
// decides atomically; a request is allowed while the count is within the
// limit. An expired window starts over at 1.
const allowSQL = `
INSERT INTO fletch_ratelimits AS r (key, count, reset_at)
VALUES ($1, 1, now() + $2::bigint * interval '1 millisecond')
ON CONFLICT (key) DO UPDATE SET
    count    = CASE WHEN r.reset_at <= now() THEN 1 ELSE r.count + 1 END,
    reset_at = CASE WHEN r.reset_at <= now() THEN now() + $2::bigint * interval '1 millisecond' ELSE r.reset_at END
RETURNING count, (extract(epoch FROM (r.reset_at - now())) * 1000)::float8`

// Allow implements ratelimit.Store.
func (s *Store) Allow(ctx context.Context, key string, limit int, window time.Duration) (ratelimit.Result, error) {
	if limit <= 0 || window <= 0 {
		return ratelimit.Result{}, errors.New("ratelimit/postgres: limit and window must be positive")
	}
	ms := max(window.Milliseconds(), 1)
	var count int64
	var ttlMS float64
	if err := s.db.QueryRow(ctx, allowSQL, key, ms).Scan(&count, &ttlMS); err != nil {
		return ratelimit.Result{}, fmt.Errorf("ratelimit/postgres: %w", err)
	}
	reset := time.Duration(max(ttlMS, 0) * float64(time.Millisecond))
	res := ratelimit.Result{
		Allowed:   count <= int64(limit),
		Limit:     limit,
		Remaining: int(max(int64(limit)-count, 0)),
		Reset:     s.now().Add(reset),
	}
	if !res.Allowed {
		res.RetryAfter = reset
	}
	return res, nil
}

// Sweep deletes expired windows and returns how many it removed. Run it
// now and then, for example every few minutes, to keep the table small.
func (s *Store) Sweep(ctx context.Context) (int64, error) {
	tag, err := s.db.Exec(ctx, `DELETE FROM fletch_ratelimits WHERE reset_at <= now()`)
	if err != nil {
		return 0, fmt.Errorf("ratelimit/postgres: %w", err)
	}
	return tag.RowsAffected(), nil
}
