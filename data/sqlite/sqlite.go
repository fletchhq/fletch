// Package sqlite opens SQLite databases with the pure-Go modernc.org/sqlite
// driver, so CGO_ENABLED=0 builds work, and builds per-test database clones
// from a migrated template.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/data"
	_ "modernc.org/sqlite"
)

// DB is a *sql.DB that can describe itself for `fletch ax inspect`.
type DB struct {
	*sql.DB
	desc data.Description
}

// Describe reports the provider and a redacted DSN.
func (d *DB) Describe() data.Description {
	return data.Description{Provider: d.desc.Provider, Settings: cloneMap(d.desc.Settings)}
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

// Open returns a database for dsn, a file path, a file: URI, or ":memory:",
// with foreign keys on, a 5 second busy timeout, and WAL for file databases.
// It does not touch the file until first use. An in-memory database is limited
// to one connection, since every connection would otherwise get its own.
func Open(dsn string) (*DB, error) {
	mem := isMemory(dsn)
	target := dsn
	switch {
	case dsn == "":
		target = ":memory:"
	case !mem && !strings.HasPrefix(dsn, "file:"):
		target = "file:" + dsn
	}
	pragmas := []string{"foreign_keys(1)", "busy_timeout(5000)"}
	if !mem {
		pragmas = append(pragmas, "journal_mode(WAL)")
	}
	sep := "?"
	if strings.Contains(target, "?") {
		sep = "&"
	}
	var b strings.Builder
	b.WriteString(target)
	for _, p := range pragmas {
		b.WriteString(sep + "_pragma=" + p)
		sep = "&"
	}
	db, err := sql.Open("sqlite", b.String())
	if err != nil {
		return nil, err
	}
	if mem {
		db.SetMaxOpenConns(1)
		db.SetMaxIdleConns(1)
	}
	journal := "wal"
	if mem {
		journal = "memory"
	}
	return &DB{DB: db, desc: data.Description{Provider: "data.sqlite", Settings: map[string]string{
		"dsn":          data.RedactDSN(dsn),
		"foreign_keys": "on",
		"busy_timeout": "5000ms",
		"journal_mode": journal,
	}}}, nil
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
// schema and data. It is closed when the test ends.
func (t *Template) Clone(tb testing.TB) *DB {
	tb.Helper()
	db, err := Open(":memory:")
	if err != nil {
		tb.Fatalf("sqlite: clone: %v", err)
	}
	tb.Cleanup(func() { db.Close() })
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		tb.Fatalf("sqlite: clone: %v", err)
	}
	defer conn.Close()
	err = conn.Raw(func(dc any) error {
		s, ok := dc.(serializer)
		if !ok {
			return errors.New("driver connection cannot deserialize")
		}
		return s.Deserialize(t.image)
	})
	if err != nil {
		tb.Fatalf("sqlite: clone: %v", err)
	}
	return db
}
