package data

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MigrationsTable records which migrations have been applied.
const MigrationsTable = "fletch_schema_migrations"

var versionRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// Migration is one *.sql file.
type Migration struct {
	Version string // the file name without .sql
	SQL     string
}

// Migrations reads the *.sql files at the root of fsys in file-name order.
func Migrations(fsys fs.FS) ([]Migration, error) {
	out, err := readMigrations(fsys, ".")
	if err != nil {
		return nil, err
	}
	sortMigrations(out)
	return out, nil
}

// DialectMigrations reads the *.sql files at the root of fsys, shared by
// every dialect, together with those of the dialect's subdirectory
// (sqlite/ or postgres/), in version order. A dialect file replaces the
// shared file of the same version, so 0001_init.sql at the root can hold
// portable SQL while postgres/0001_init.sql overrides it on Postgres. A
// missing subdirectory, or an empty dialect, gives the root files alone;
// subdirectories of other dialects are never read.
func DialectMigrations(fsys fs.FS, dialect Dialect) ([]Migration, error) {
	out, err := readMigrations(fsys, ".")
	if err != nil {
		return nil, err
	}
	if dialect != "" {
		own, err := readMigrations(fsys, string(dialect))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		for _, m := range own {
			i := slices.IndexFunc(out, func(x Migration) bool { return x.Version == m.Version })
			if i >= 0 {
				out[i] = m
			} else {
				out = append(out, m)
			}
		}
	}
	sortMigrations(out)
	return out, nil
}

func readMigrations(fsys fs.FS, dir string) ([]Migration, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if err != nil {
		return nil, fmt.Errorf("data: read migrations: %w", err)
	}
	var out []Migration
	for _, e := range entries {
		if e.IsDir() || path.Ext(e.Name()) != ".sql" {
			continue
		}
		version := strings.TrimSuffix(e.Name(), ".sql")
		if !versionRe.MatchString(version) {
			return nil, fmt.Errorf("data: migration file name %q has characters outside [A-Za-z0-9_.-]", e.Name())
		}
		name := path.Join(dir, e.Name())
		b, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("data: read migration %s: %w", name, err)
		}
		out = append(out, Migration{Version: version, SQL: string(b)})
	}
	return out, nil
}

func sortMigrations(ms []Migration) {
	slices.SortFunc(ms, func(a, b Migration) int { return strings.Compare(a.Version, b.Version) })
}

// DialectOf reports the dialect of db from the package of its driver:
// SQLite for modernc.org/sqlite and other sqlite drivers, Postgres for pgx
// and lib/pq, and "" for anything else. It does no I/O.
func DialectOf(db *sql.DB) Dialect {
	t := reflect.TypeOf(db.Driver())
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return ""
	}
	p := strings.ToLower(t.PkgPath())
	switch {
	case strings.Contains(p, "sqlite"):
		return SQLite
	case strings.Contains(p, "pgx"), strings.Contains(p, "lib/pq"), strings.Contains(p, "postgres"):
		return Postgres
	}
	return ""
}

// MigrateDir applies the not-yet-applied *.sql files of fsys in file-name
// order, each in its own transaction, and records them in
// fletch_schema_migrations. It needs no external tool and works on SQLite and
// Postgres. A file that has already been applied is never re-run, even if its
// contents changed. It returns the versions it applied.
//
// The files are those of DialectMigrations for DialectOf(db): the root of
// fsys plus its sqlite/ or postgres/ subdirectory, when there is one.
//
// On Postgres it holds a session advisory lock on one connection for the
// whole run, so app replicas may all call it at startup: one applies the
// files and the others then find them applied. Concurrent calls against one
// SQLite database are not coordinated; run it from one process.
func MigrateDir(ctx context.Context, db *sql.DB, fsys fs.FS) ([]string, error) {
	dialect := DialectOf(db)
	migs, err := DialectMigrations(fsys, dialect)
	if err != nil {
		return nil, err
	}
	if dialect != Postgres {
		return migrateOn(ctx, db, migs)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(`+migrateLockKey+`)`); err != nil {
		return nil, fmt.Errorf("data: take migration lock: %w", err)
	}
	done, err := migrateOn(ctx, conn, migs)
	if _, uerr := conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock(`+migrateLockKey+`)`); uerr != nil {
		err = errors.Join(err, fmt.Errorf("data: release migration lock: %w", uerr))
	}
	return done, err
}

// migrateLockKey is the Postgres advisory lock MigrateDir holds: the
// FNV-1a 64 hash of "fletch:fletch_schema_migrations", shifted to stay
// positive, so it differs from nock's migrator lock.
var migrateLockKey = func() string {
	h := fnv.New64a()
	h.Write([]byte("fletch:" + MigrationsTable))
	return strconv.FormatInt(int64(h.Sum64()>>1), 10)
}()

// migrateConn is the part of *sql.DB and *sql.Conn that migrateOn uses.
type migrateConn interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error)
}

func migrateOn(ctx context.Context, db migrateConn, migs []Migration) ([]string, error) {
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+MigrationsTable+` (
		version TEXT PRIMARY KEY,
		applied_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
	)`); err != nil {
		return nil, fmt.Errorf("data: create %s: %w", MigrationsTable, err)
	}
	applied := map[string]bool{}
	rows, err := db.QueryContext(ctx, `SELECT version FROM `+MigrationsTable)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			rows.Close()
			return nil, err
		}
		applied[v] = true
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var done []string
	for _, m := range migs {
		if applied[m.Version] {
			continue
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return done, err
		}
		if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
			tx.Rollback()
			return done, fmt.Errorf("data: migration %s: %w", m.Version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+MigrationsTable+` (version) VALUES ('`+m.Version+`')`); err != nil {
			tx.Rollback()
			return done, fmt.Errorf("data: record migration %s: %w", m.Version, err)
		}
		if err := tx.Commit(); err != nil {
			return done, fmt.Errorf("data: commit migration %s: %w", m.Version, err)
		}
		done = append(done, m.Version)
	}
	return done, nil
}
