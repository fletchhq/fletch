// Package postgres is a cache.Cache backed by a Postgres table, for apps that
// want a shared cache without running Redis. Entries expire by TTL; Sweep
// removes the dead rows.
package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fletchhq/fletch/cache"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SchemaSQL returns the DDL for the cache table. It is safe to run again.
// The table is UNLOGGED: cache contents are rebuildable, and skipping the
// write-ahead log makes writes much cheaper. They are lost after a crash and
// not copied to replicas.
func SchemaSQL() string {
	return `CREATE UNLOGGED TABLE IF NOT EXISTS fletch_cache (
    key        text        PRIMARY KEY,
    value      bytea       NOT NULL,
    expires_at timestamptz
);
CREATE INDEX IF NOT EXISTS fletch_cache_expires_at_idx ON fletch_cache (expires_at) WHERE expires_at IS NOT NULL;
`
}

// DB is the subset of *pgxpool.Pool (and pgx.Conn, pgx.Tx) the cache uses.
type DB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Option configures a Cache.
type Option func(*Cache)

// Prefix is prepended to every key, so several caches can share the table.
func Prefix(p string) Option { return func(c *Cache) { c.prefix = p } }

// Clock sets the time source for expiry. Default time.Now. Expiry is judged
// by the application's clock, so instances with very different clocks see
// entries expire at different moments.
func Clock(now func() time.Time) Option { return func(c *Cache) { c.now = now } }

// Cache is a Postgres-backed cache.Cache.
type Cache struct {
	db     DB
	prefix string
	now    func() time.Time
}

var _ cache.Cache = (*Cache)(nil)

// New returns a Cache over db, usually a *pgxpool.Pool. Create the table with
// SchemaSQL first. It does no I/O.
func New(db DB, opts ...Option) *Cache {
	c := &Cache{db: db, now: time.Now}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Get implements cache.Cache.
func (c *Cache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	var val []byte
	err := c.db.QueryRow(ctx,
		`SELECT value FROM fletch_cache WHERE key = $1 AND (expires_at IS NULL OR expires_at > $2)`,
		c.prefix+key, c.now()).Scan(&val)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cache/postgres: %w", err)
	}
	if val == nil {
		val = []byte{}
	}
	return val, true, nil
}

// Set implements cache.Cache. A ttl of zero or less never expires.
func (c *Cache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if val == nil {
		val = []byte{}
	}
	var expires *time.Time
	if ttl > 0 {
		t := c.now().Add(ttl)
		expires = &t
	}
	_, err := c.db.Exec(ctx,
		`INSERT INTO fletch_cache (key, value, expires_at) VALUES ($1, $2, $3)
		 ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, expires_at = EXCLUDED.expires_at`,
		c.prefix+key, val, expires)
	if err != nil {
		return fmt.Errorf("cache/postgres: %w", err)
	}
	return nil
}

// Delete implements cache.Cache.
func (c *Cache) Delete(ctx context.Context, key string) error {
	if _, err := c.db.Exec(ctx, `DELETE FROM fletch_cache WHERE key = $1`, c.prefix+key); err != nil {
		return fmt.Errorf("cache/postgres: %w", err)
	}
	return nil
}

// Sweep deletes expired entries, for every prefix, and returns how many it
// removed. Run it every few minutes.
func (c *Cache) Sweep(ctx context.Context) (int64, error) {
	tag, err := c.db.Exec(ctx, `DELETE FROM fletch_cache WHERE expires_at IS NOT NULL AND expires_at <= $1`, c.now())
	if err != nil {
		return 0, fmt.Errorf("cache/postgres: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Describe implements cache.Cache.
func (c *Cache) Describe() cache.Description {
	return cache.Description{Provider: "cache.postgres", Settings: map[string]string{"table": "fletch_cache", "prefix": c.prefix}}
}
