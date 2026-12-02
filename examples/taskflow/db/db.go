// Package db embeds TaskFlow's SQL: schema.sql is the current schema for
// reading, and migrations/ is what the app applies.
package db

import (
	"embed"
	"io/fs"
)

//go:embed migrations/*.sql
var files embed.FS

//go:embed schema.sql
var schema string

// Migrations returns the migration files at the root of the returned file
// system, in the shape data.MigrateDir and testkit.WithMigrations take.
func Migrations() fs.FS {
	sub, err := fs.Sub(files, "migrations")
	if err != nil {
		panic(err)
	}
	return sub
}

// Schema returns schema.sql.
func Schema() string { return schema }
