package db_test

import (
	"io/fs"
	"testing"

	"github.com/fletchhq/fletch/examples/taskflow/db"
)

func TestSchemaMatchesTheMigrations(t *testing.T) {
	b, err := fs.ReadFile(db.Migrations(), "0001_init.sql")
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != db.Schema() {
		t.Error("db/schema.sql differs from db/migrations/0001_init.sql; keep them in step")
	}
}
