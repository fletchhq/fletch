package main

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/sqlite"
)

// loadSchema answers the schema tool: the tables declared in modules/*/schema.go
// and database/schema.go when there are any, else db/schema.sql when it exists, else the
// result of applying the app's migrations to a scratch in-memory database.
func loadSchema(ctx context.Context, only string) (schemaResult, error) {
	if hasNockSchema(".") {
		return nockSchema(".", only)
	}
	file := filepath.Join("db", "schema.sql")
	if _, err := os.Stat(file); err == nil {
		return readSchema(file, only)
	}
	dir := filepath.Join("db", "migrations")
	if !hasMigrations(dir) {
		return schemaResult{}, &ax.ToolError{Code: "no_schema", Message: "neither db/schema.sql nor db/migrations/*.sql exists", Hint: "write the desired schema to db/schema.sql or add migrations to db/migrations"}
	}
	return schemaFromMigrations(ctx, dir, only)
}

// hasMigrations reports whether data.MigrateDir would find any SQLite
// migration under base: shared files at its root or files in base/sqlite.
func hasMigrations(base string) bool {
	migs, err := data.DialectMigrations(os.DirFS(base), data.SQLite)
	if err != nil {
		return !errors.Is(err, fs.ErrNotExist)
	}
	return len(migs) > 0
}

func schemaFromMigrations(ctx context.Context, dir, only string) (schemaResult, error) {
	db, err := sqlite.Open(":memory:")
	if err != nil {
		return schemaResult{}, err
	}
	defer db.Close()
	if _, err := data.MigrateDir(ctx, db.DB, os.DirFS(dir)); err != nil {
		return schemaResult{}, &ax.ToolError{Code: "migrations_failed", Message: err.Error(), Hint: "the migrations in " + filepath.ToSlash(dir) + " must apply to SQLite; for another database write db/schema.sql"}
	}
	res := schemaResult{File: filepath.ToSlash(dir), Tables: []schemaTable{}}
	names, err := queryStrings(ctx, db.DB, `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name <> ? ORDER BY rowid`, data.MigrationsTable)
	if err != nil {
		return schemaResult{}, err
	}
	for _, name := range names {
		t, err := introspectTable(ctx, db.DB, name)
		if err != nil {
			return schemaResult{}, err
		}
		if only != "" && name != only {
			continue
		}
		res.Tables = append(res.Tables, t)
	}
	if only != "" && len(res.Tables) == 0 {
		return schemaResult{}, &ax.ToolError{Code: "no_table", Message: "the migrations in " + filepath.ToSlash(dir) + " create no table " + only}
	}
	return res, nil
}

func queryStrings(ctx context.Context, db *sql.DB, q string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

func quoteLit(s string) string { return `'` + strings.ReplaceAll(s, `'`, `''`) + `'` }

func introspectTable(ctx context.Context, db *sql.DB, name string) (schemaTable, error) {
	t := schemaTable{Name: name, Columns: []schemaColumn{}}
	rows, err := db.QueryContext(ctx, "PRAGMA table_info("+quoteLit(name)+")")
	if err != nil {
		return t, err
	}
	for rows.Next() {
		var cid, notNull, pk int
		var cname, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &cname, &ctype, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return t, err
		}
		t.Columns = append(t.Columns, schemaColumn{Name: cname, Type: ctype, NotNull: notNull != 0, PrimaryKey: pk > 0, Default: dflt.String})
	}
	if err := closeRows(rows); err != nil {
		return t, err
	}

	rows, err = db.QueryContext(ctx, "PRAGMA foreign_key_list("+quoteLit(name)+")")
	if err != nil {
		return t, err
	}
	fkAt := map[int]int{}
	for rows.Next() {
		var id, seq int
		var ref, from string
		var to sql.NullString
		var onUpdate, onDelete, match string
		if err := rows.Scan(&id, &seq, &ref, &from, &to, &onUpdate, &onDelete, &match); err != nil {
			rows.Close()
			return t, err
		}
		i, ok := fkAt[id]
		if !ok {
			i = len(t.ForeignKeys)
			fkAt[id] = i
			t.ForeignKeys = append(t.ForeignKeys, schemaFK{RefTable: ref})
		}
		t.ForeignKeys[i].Columns = append(t.ForeignKeys[i].Columns, from)
		if to.Valid {
			t.ForeignKeys[i].RefColumns = append(t.ForeignKeys[i].RefColumns, to.String)
		}
	}
	if err := closeRows(rows); err != nil {
		return t, err
	}

	rows, err = db.QueryContext(ctx, "PRAGMA index_list("+quoteLit(name)+")")
	if err != nil {
		return t, err
	}
	var idx []schemaIndex
	for rows.Next() {
		var seq, unique, partial int
		var iname, origin string
		if err := rows.Scan(&seq, &iname, &unique, &origin, &partial); err != nil {
			rows.Close()
			return t, err
		}
		if origin == "pk" {
			continue
		}
		idx = append(idx, schemaIndex{Name: iname, Unique: unique != 0})
	}
	if err := closeRows(rows); err != nil {
		return t, err
	}
	for _, ix := range idx {
		cols, err := indexColumns(ctx, db, ix.Name)
		if err != nil {
			return t, err
		}
		ix.Columns = cols
		t.Indexes = append(t.Indexes, ix)
	}
	return t, nil
}

func indexColumns(ctx context.Context, db *sql.DB, index string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "PRAGMA index_info("+quoteLit(index)+")")
	if err != nil {
		return nil, err
	}
	var cols []string
	for rows.Next() {
		var seq, cid int
		var name sql.NullString
		if err := rows.Scan(&seq, &cid, &name); err != nil {
			rows.Close()
			return nil, err
		}
		cols = append(cols, name.String)
	}
	return cols, closeRows(rows)
}

func closeRows(rows *sql.Rows) error {
	err := rows.Err()
	if cerr := rows.Close(); err == nil {
		err = cerr
	}
	return err
}
