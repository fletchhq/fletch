package cache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
)

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type sqliteConfig struct {
	table string
	now   func() time.Time
}

// SQLiteOption configures SQLite.
type SQLiteOption func(*sqliteConfig)

// WithTable sets the table name. The default is fletch_cache.
func WithTable(name string) SQLiteOption {
	return func(c *sqliteConfig) { c.table = name }
}

// WithSQLiteClock sets the clock used for expiry, for deterministic tests.
func WithSQLiteClock(now func() time.Time) SQLiteOption {
	return func(c *sqliteConfig) {
		if now != nil {
			c.now = now
		}
	}
}

type sqliteCache struct {
	db  *sql.DB
	cfg sqliteConfig
	err error

	mu    sync.Mutex
	ready bool
}

// SQLite returns a cache stored in a table of db, which the app owns and
// opens with a SQLite driver. The table is created on first use.
func SQLite(db *sql.DB, opts ...SQLiteOption) Cache {
	cfg := sqliteConfig{table: "fletch_cache", now: time.Now}
	for _, o := range opts {
		o(&cfg)
	}
	c := &sqliteCache{db: db, cfg: cfg}
	if db == nil {
		c.err = errors.New("cache: nil *sql.DB")
	} else if !identRe.MatchString(cfg.table) {
		c.err = fmt.Errorf("cache: invalid table name %q", cfg.table)
	}
	return c
}

func (c *sqliteCache) init(ctx context.Context) error {
	if c.err != nil {
		return c.err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ready {
		return nil
	}
	_, err := c.db.ExecContext(ctx, fmt.Sprintf(
		`CREATE TABLE IF NOT EXISTS %s (key TEXT PRIMARY KEY, value BLOB NOT NULL, expires_at INTEGER)`, c.cfg.table))
	if err != nil {
		return err
	}
	c.ready = true
	return nil
}

func (c *sqliteCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := c.init(ctx); err != nil {
		return nil, false, err
	}
	var val []byte
	var exp sql.NullInt64
	err := c.db.QueryRowContext(ctx, fmt.Sprintf(`SELECT value, expires_at FROM %s WHERE key = ?`, c.cfg.table), key).Scan(&val, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if exp.Valid {
		now := c.cfg.now().UnixNano()
		if now >= exp.Int64 {
			_, err := c.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE key = ? AND expires_at = ?`, c.cfg.table), key, exp.Int64)
			return nil, false, err
		}
	}
	if val == nil {
		val = []byte{}
	}
	return val, true, nil
}

func (c *sqliteCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := c.init(ctx); err != nil {
		return err
	}
	var exp sql.NullInt64
	if ttl > 0 {
		exp = sql.NullInt64{Int64: c.cfg.now().Add(ttl).UnixNano(), Valid: true}
	}
	if val == nil {
		val = []byte{}
	}
	_, err := c.db.ExecContext(ctx, fmt.Sprintf(
		`INSERT INTO %s (key, value, expires_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value = excluded.value, expires_at = excluded.expires_at`, c.cfg.table),
		key, val, exp)
	return err
}

func (c *sqliteCache) Delete(ctx context.Context, key string) error {
	if err := c.init(ctx); err != nil {
		return err
	}
	_, err := c.db.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE key = ?`, c.cfg.table), key)
	return err
}

func (c *sqliteCache) Describe() Description {
	return Description{Provider: "cache.sqlite", Settings: map[string]string{"table": c.cfg.table}}
}
