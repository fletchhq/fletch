// Package sqlite opens SQLite databases for nock with the pure-Go
// modernc.org/sqlite driver (CGO_ENABLED=0), normalizes constraint errors,
// reports statements to nock query observers, and builds fast per-test
// clones of a migrated template.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
	msqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// DB is a nock database on SQLite.
type DB struct {
	*nock.Database
	dsn  string
	keep driver.Conn
}

// Close closes the database. An in-memory database is freed here.
func (d *DB) Close() error {
	err := d.Database.Close()
	if d.keep != nil {
		err = errors.Join(err, d.keep.Close())
	}
	return err
}

// Migrator returns a migrator for the migrations at the root of fsys.
func (d *DB) Migrator(fsys fs.FS, opts ...migrate.Option) *migrate.Migrator {
	return migrate.New(d.Database, fsys, opts...)
}

type config struct {
	nockOpts []nock.Option
}

// Option configures Open.
type Option func(*config)

// WithObserver reports every statement to o.
func WithObserver(o nock.QueryObserver) Option {
	return func(c *config) { c.nockOpts = append(c.nockOpts, nock.WithObserver(o)) }
}

// WithBeginHook runs fn at the start of every transaction.
func WithBeginHook(fn func(ctx context.Context, tx *nock.Transaction) error) Option {
	return func(c *config) { c.nockOpts = append(c.nockOpts, nock.WithBeginHook(fn)) }
}

// MemoryConns is how many connections an in-memory database may use.
const MemoryConns = 4

var memSeq atomic.Uint64

// Open opens dsn: a file path, a file: URI, or ":memory:" (or "") for a
// private in-memory database. It turns foreign keys on, sets a 5 second busy
// timeout, makes write transactions BEGIN IMMEDIATE, writes times in
// SQLite's own layout, and uses WAL for files. Settings already in the DSN
// win.
//
// An in-memory database gets a unique shared-cache name and MemoryConns
// connections with read_uncommitted, so a query can run while a transaction
// is open on another connection. It lives until Close.
func Open(dsn string, opts ...Option) (*DB, error) {
	var cfg config
	for _, o := range opts {
		o(&cfg)
	}
	mem := dsn == "" || dsn == ":memory:"
	target := dsn
	switch {
	case mem:
		target = fmt.Sprintf("file:nock_mem_%d?mode=memory&cache=shared", memSeq.Add(1))
	case !strings.HasPrefix(dsn, "file:"):
		target = "file:" + dsn
	}
	var params []string
	addPragma := func(name, value string) {
		if !strings.Contains(target, "_pragma="+name) {
			params = append(params, "_pragma="+name+"("+value+")")
		}
	}
	addPragma("foreign_keys", "1")
	addPragma("busy_timeout", "5000")
	if mem {
		addPragma("read_uncommitted", "1")
	} else if !strings.Contains(target, "mode=memory") {
		addPragma("journal_mode", "WAL")
	}
	if !strings.Contains(target, "_txlock=") {
		params = append(params, "_txlock=immediate")
	}
	if !strings.Contains(target, "_time_format=") && !strings.Contains(target, "_time_integer_format=") {
		params = append(params, "_time_format=sqlite")
	}
	full := target
	if len(params) > 0 {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		full += sep + strings.Join(params, "&")
	}
	sdb, err := sql.Open("sqlite", full)
	if err != nil {
		return nil, err
	}
	out := &DB{dsn: full}
	if mem {
		keep, err := sdb.Driver().Open(full)
		if err != nil {
			sdb.Close()
			return nil, fmt.Errorf("sqlite: open in-memory database: %w", err)
		}
		out.keep = keep
		sdb.SetMaxOpenConns(MemoryConns)
		sdb.SetMaxIdleConns(MemoryConns)
	}
	out.Database = nock.Wrap(sdb, nock.SQLite, append([]nock.Option{nock.WithErrorMapper(NormalizeError)}, cfg.nockOpts...)...)
	return out, nil
}

// NormalizeError wraps SQLite's unique, primary key, and foreign key
// constraint errors with nock.ErrUniqueViolation and nock.ErrForeignKey.
func NormalizeError(err error) error {
	var se *msqlite.Error
	if !errors.As(err, &se) {
		return err
	}
	switch se.Code() {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return fmt.Errorf("%w: %w", nock.ErrUniqueViolation, err)
	case sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY:
		return fmt.Errorf("%w: %w", nock.ErrForeignKey, err)
	}
	return err
}

// Memory returns an empty in-memory database that is closed when the test
// ends.
func Memory(tb testing.TB, opts ...Option) *DB {
	tb.Helper()
	db, err := Open(":memory:", opts...)
	if err != nil {
		tb.Fatalf("sqlite: memory: %v", err)
	}
	tb.Cleanup(func() { db.Close() })
	return db
}

// Template is a migrated database image that tests clone.
type Template struct{ image []byte }

type serializer interface {
	Serialize() ([]byte, error)
	Deserialize([]byte) error
}

// NewTemplate runs the migrations of fsys (nil for none) on a fresh
// in-memory database and keeps its image. Build it once per package, in
// TestMain or a sync.Once, and Clone it per test.
func NewTemplate(ctx context.Context, migrations fs.FS) (*Template, error) {
	db, err := Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if migrations != nil {
		if _, err := db.Migrator(migrations).Up(ctx); err != nil {
			return nil, err
		}
	}
	conn, err := db.StdDB().Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var image []byte
	err = conn.Raw(func(dc any) error {
		s, ok := dc.(serializer)
		if !ok {
			return errors.New("driver connection cannot serialize")
		}
		image, err = s.Serialize()
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: snapshot template: %w", err)
	}
	return &Template{image: image}, nil
}

// Clone returns a new in-memory database holding the template's schema and
// rows, isolated from every other clone and closed when the test ends.
func (t *Template) Clone(tb testing.TB, opts ...Option) *DB {
	tb.Helper()
	db := Memory(tb, opts...)
	if err := restore(db, t.image); err != nil {
		tb.Fatalf("sqlite: clone: %v", err)
	}
	return db
}

type backuper interface {
	NewBackup(dstURI string) (*msqlite.Backup, error)
}

// restore loads image into db through a private connection and the backup
// API, since Deserialize would move a connection out of the shared cache.
func restore(db *DB, image []byte) error {
	src, err := db.StdDB().Driver().Open(":memory:")
	if err != nil {
		return err
	}
	defer src.Close()
	s, ok := src.(serializer)
	if !ok {
		return errors.New("driver connection cannot deserialize")
	}
	if err := s.Deserialize(image); err != nil {
		return err
	}
	b, ok := src.(backuper)
	if !ok {
		return errors.New("driver connection cannot back up")
	}
	bk, err := b.NewBackup(db.dsn)
	if err != nil {
		return err
	}
	if _, err := bk.Step(-1); err != nil {
		_ = bk.Finish()
		return err
	}
	return bk.Finish()
}
