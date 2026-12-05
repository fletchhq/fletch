// Package sqlite opens SQLite databases with the pure-Go modernc.org/sqlite
// driver, so CGO_ENABLED=0 builds work, and builds per-test database clones
// from a migrated template.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/data"
	msqlite "modernc.org/sqlite"
)

// DB is a *sql.DB that can describe itself for `fletch ax inspect`.
type DB struct {
	*sql.DB
	desc data.Description
	dsn  string
	keep driver.Conn
}

// Describe reports the provider and a redacted DSN.
func (d *DB) Describe() data.Description {
	return data.Description{Provider: d.desc.Provider, Settings: cloneMap(d.desc.Settings)}
}

// Close closes the database. An in-memory database is freed here, so close
// d, not d.DB.
func (d *DB) Close() error {
	err := d.DB.Close()
	if d.keep != nil {
		err = errors.Join(err, d.keep.Close())
	}
	return err
}

func cloneMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func isMemory(dsn string) bool {
	return dsn == "" || dsn == ":memory:" || strings.Contains(dsn, ":memory:") || strings.Contains(dsn, "mode=memory")
}

// privateMemory reports whether dsn asks for a database of its own in memory
// (":memory:", "" or "file::memory:"), which Open gives a unique shared-cache
// name so its connections see one database.
func privateMemory(dsn string) (query string, ok bool) {
	switch {
	case dsn == "", dsn == ":memory:", dsn == "file::memory:":
		return "", true
	case strings.HasPrefix(dsn, "file::memory:?"):
		q := strings.TrimPrefix(dsn, "file::memory:?")
		if strings.Contains(q, "cache=shared") {
			return "", false
		}
		return q, true
	}
	return "", false
}

// sharedMemory reports whether dsn names an in-memory database with
// cache=shared, such as "file::memory:?cache=shared" or
// "file:name?mode=memory&cache=shared", whose connections all see one
// database, so it can use a pool like ":memory:" does.
func sharedMemory(dsn string) bool {
	_, q, ok := strings.Cut(dsn, "?")
	if !ok || !isMemory(dsn) {
		return false
	}
	for _, kv := range strings.Split(q, "&") {
		if kv == "cache=shared" {
			return true
		}
	}
	return false
}

func hasPragma(dsn, name string) bool {
	_, rawQuery, ok := strings.Cut(dsn, "?")
	if !ok {
		return false
	}
	vals, err := url.ParseQuery(rawQuery)
	if err != nil {
		return false
	}
	want := strings.ToLower(name)
	for _, p := range vals["_pragma"] {
		pl := strings.ToLower(strings.TrimSpace(p))
		if !strings.HasPrefix(pl, want) {
			continue
		}
		tail := pl[len(want):]
		if tail == "" {
			return true
		}
		switch tail[0] {
		case '(', '=', ' ', '\t':
			rest := strings.TrimSpace(tail)
			if rest == "" || rest[0] == '(' || rest[0] == '=' {
				return true
			}
		}
	}
	return false
}

// MemoryConns is how many connections an in-memory database opened with
// ":memory:" or a shared-cache memory URI may use at once.
const MemoryConns = 4

// DefaultTimeFormat is the modernc _time_format Open sets when the DSN has
// none: "2006-01-02 15:04:05.999999999-07:00", which sorts, matches
// CURRENT_TIMESTAMP, and is read by SQLite's date and time functions.
const DefaultTimeFormat = "sqlite"

type config struct {
	timeFormat string
}

// Option configures OpenWithOptions.
type Option func(*config)

// WithTimeFormat sets the modernc _time_format used to write time.Time
// values: "sqlite" (the default), "datetime", or "string_no_monotonic". An
// empty format keeps the driver's own, Go's Time.String. A _time_format or
// _time_integer_format in the DSN wins over it.
func WithTimeFormat(format string) Option { return func(c *config) { c.timeFormat = format } }

var memSeq atomic.Uint64

// Open returns a database for dsn, a file path, a file: URI, or ":memory:".
// It is OpenWithOptions with no options.
func Open(dsn string) (*DB, error) { return OpenWithOptions(dsn) }

// OpenWithOptions returns a database for dsn, a file path, a file: URI, or
// ":memory:", with foreign keys on, a 5 second busy timeout, transactions
// that take the write lock when they begin (BEGIN IMMEDIATE; read-only
// transactions excepted), times written in SQLite's own layout, and WAL for
// file databases. Settings already in the DSN are kept.
//
// ":memory:" (or "" or "file::memory:") gets a database of its own under a
// unique shared-cache name, with MemoryConns connections and read_uncommitted
// on, so a query can run while *sql.Rows are open or while a transaction is
// open on another connection; such a query sees the transaction's
// uncommitted rows. A write outside that transaction still waits for it to
// end. A shared-cache memory URI ("file::memory:?cache=shared" or
// "file:name?mode=memory&cache=shared") keeps its name and is pooled the
// same way. Other in-memory DSNs are used as given, with one connection.
//
// A file database does no I/O until first use. An in-memory one holds a
// connection from Open to Close, since SQLite frees it with its last
// connection.
func OpenWithOptions(dsn string, opts ...Option) (*DB, error) {
	cfg := config{timeFormat: DefaultTimeFormat}
	for _, o := range opts {
		o(&cfg)
	}
	mem := isMemory(dsn)
	memQuery, private := privateMemory(dsn)
	pooled := private || sharedMemory(dsn)
	target := dsn
	switch {
	case private:
		target = fmt.Sprintf("file:fletch_mem_%d?mode=memory&cache=shared", memSeq.Add(1))
		if memQuery != "" {
			target += "&" + memQuery
		}
	case !mem && !strings.HasPrefix(dsn, "file:"):
		target = "file:" + dsn
	}
	pragmas := []string{"foreign_keys(1)", "busy_timeout(5000)"}
	if !mem {
		pragmas = append(pragmas, "journal_mode(WAL)")
	}
	if pooled && !hasPragma(dsn, "read_uncommitted") {
		pragmas = append(pragmas, "read_uncommitted(1)")
	}
	var params []string
	for _, p := range pragmas {
		params = append(params, "_pragma="+p)
	}
	if !hasParam(target, "_txlock") {
		params = append(params, "_txlock=immediate")
	}
	if cfg.timeFormat != "" && !hasParam(target, "_time_format") && !hasParam(target, "_time_integer_format") {
		params = append(params, "_time_format="+cfg.timeFormat)
	}
	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	full := target + sep + strings.Join(params, "&")
	db, err := sql.Open("sqlite", full)
	if err != nil {
		return nil, err
	}
	out := &DB{DB: db, dsn: full}
	settings := map[string]string{
		"dsn":          data.RedactDSN(dsn),
		"foreign_keys": "on",
		"busy_timeout": "5000ms",
		"journal_mode": "wal",
		"time_format":  timeFormatSetting(target, cfg.timeFormat),
	}
	switch {
	case pooled:
		keep, err := db.Driver().Open(full)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("sqlite: open %s: %w", dsn, err)
		}
		out.keep = keep
		db.SetMaxOpenConns(MemoryConns)
		db.SetMaxIdleConns(MemoryConns)
		settings["journal_mode"] = "memory"
		settings["max_open_conns"] = strconv.Itoa(MemoryConns)
	case mem:
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
		settings["journal_mode"] = "memory"
		settings["max_open_conns"] = "1"
	}
	out.desc = data.Description{Provider: "data.sqlite", Settings: settings}
	return out, nil
}

func hasParam(dsn, name string) bool {
	_, q, ok := strings.Cut(dsn, "?")
	if !ok {
		return false
	}
	for kv := range strings.SplitSeq(q, "&") {
		if k, _, _ := strings.Cut(kv, "="); k == name {
			return true
		}
	}
	return false
}

func timeFormatSetting(dsn, format string) string {
	_, q, _ := strings.Cut(dsn, "?")
	for kv := range strings.SplitSeq(q, "&") {
		if k, v, _ := strings.Cut(kv, "="); k == "_time_integer_format" || k == "_time_format" {
			return v
		}
	}
	if format == "" {
		return "go"
	}
	return format
}

// Template is a migrated database image that tests clone.
type Template struct {
	image []byte
}

type serializer interface {
	Serialize() ([]byte, error)
	Deserialize([]byte) error
}

// NewTemplate migrates a fresh in-memory database with migrations (nil for an
// empty schema) and keeps its image. Call it once per test package, for
// example in TestMain.
func NewTemplate(ctx context.Context, migrations fs.FS) (*Template, error) {
	db, err := Open(":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if migrations != nil {
		if _, err := data.MigrateDir(ctx, db.DB, migrations); err != nil {
			return nil, err
		}
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var image []byte
	err = conn.Raw(func(dc any) error {
		s, ok := dc.(serializer)
		if !ok {
			return errors.New("sqlite: driver connection cannot serialize")
		}
		var err error
		image, err = s.Serialize()
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("sqlite: snapshot template: %w", err)
	}
	return &Template{image: image}, nil
}

// Clone returns a new, isolated in-memory database holding the template's
// schema and data, opened like Open(":memory:"). It is closed when the test
// ends.
func (t *Template) Clone(tb testing.TB) *DB {
	tb.Helper()
	db, err := Open(":memory:")
	if err != nil {
		tb.Fatalf("sqlite: clone: %v", err)
	}
	tb.Cleanup(func() { db.Close() })
	if err := restore(db, t.image); err != nil {
		tb.Fatalf("sqlite: clone: %v", err)
	}
	return db
}

type backuper interface {
	NewBackup(dstURI string) (*msqlite.Backup, error)
}

// restore loads image into db. Deserialize would move the connection it
// runs on out of the shared cache, so the image goes into a private
// connection and is copied over with the backup API.
func restore(db *DB, image []byte) error {
	src, err := db.Driver().Open(":memory:")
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
