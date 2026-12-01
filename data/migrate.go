package data

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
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
	entries, err := fs.ReadDir(fsys, ".")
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
		b, err := fs.ReadFile(fsys, e.Name())
		if err != nil {
			return nil, fmt.Errorf("data: read migration %s: %w", e.Name(), err)
		}
		out = append(out, Migration{Version: version, SQL: string(b)})
	}
	slices.SortFunc(out, func(a, b Migration) int { return strings.Compare(a.Version, b.Version) })
	return out, nil
}

// MigrateDir applies the not-yet-applied *.sql files of fsys in file-name
// order, each in its own transaction, and records them in
// fletch_schema_migrations. It needs no external tool and works on SQLite and
// Postgres. A file that has already been applied is never re-run, even if its
// contents changed. It returns the versions it applied.
//
// Concurrent MigrateDir calls against one database are not coordinated; run
// it from one process at startup or from `fletch db migrate`.
func MigrateDir(ctx context.Context, db *sql.DB, fsys fs.FS) ([]string, error) {
	migs, err := Migrations(fsys)
	if err != nil {
		return nil, err
	}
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
