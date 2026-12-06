package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, files map[string]string) {
	t.Helper()
	for name, src := range files {
		p := filepath.FromSlash(name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

const migration1 = `CREATE TABLE boards (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL DEFAULT 'untitled'
);
`
const migration2 = `CREATE TABLE tasks (
  id INTEGER PRIMARY KEY,
  board_id INTEGER NOT NULL REFERENCES boards(id) ON DELETE CASCADE,
  title TEXT
);
CREATE UNIQUE INDEX tasks_board_title ON tasks (board_id, title);
ALTER TABLE boards ADD COLUMN archived INTEGER NOT NULL DEFAULT 0;
`

func TestSchemaToolFromMigrations(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"db/migrations/0001_boards.sql": migration1,
		"db/migrations/0002_tasks.sql":  migration2,
	})
	out, errOut, code := runCLI(t, "inspect", "schema", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	var res schemaResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Tables)
	want := `[{"name":"boards","columns":[{"name":"id","type":"INTEGER","primary_key":true},{"name":"name","type":"TEXT","not_null":true,"default":"'untitled'"},{"name":"archived","type":"INTEGER","not_null":true,"default":"0"}]},` +
		`{"name":"tasks","columns":[{"name":"id","type":"INTEGER","primary_key":true},{"name":"board_id","type":"INTEGER","not_null":true},{"name":"title","type":"TEXT"}],"foreign_keys":[{"columns":["board_id"],"ref_table":"boards","ref_columns":["id"]}],"indexes":[{"name":"tasks_board_title","columns":["board_id","title"],"unique":true}]}]`
	if string(b) != want {
		t.Fatalf("tables:\n%s\nwant:\n%s", b, want)
	}
	if strings.Contains(out, "fletch_schema_migrations") {
		t.Fatalf("the migration ledger leaked into the schema: %s", out)
	}

	out, _, code = runCLI(t, "inspect", "schema", "--json", "--args", `{"table":"tasks"}`)
	if code != 0 || !strings.Contains(out, `"name": "tasks"`) || strings.Contains(out, `"name": "boards"`) {
		t.Fatalf("one table: exit %d %s", code, out)
	}
	out, _, code = runCLI(t, "inspect", "schema", "--json", "--args", `{"table":"nope"}`)
	if code != 1 || !strings.Contains(out, `"code":"no_table"`) {
		t.Fatalf("unknown table: exit %d %s", code, out)
	}
}

func TestSchemaToolPrefersSQLiteMigrationsAndSchemaFile(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"db/migrations/0001_init.sql":        `CREATE TABLE pg_only (id uuid PRIMARY KEY DEFAULT gen_random_uuid());`,
		"db/migrations/sqlite/0001_init.sql": migration1,
	})
	out, _, code := runCLI(t, "inspect", "schema", "--json")
	if code != 0 || !strings.Contains(out, `"boards"`) || strings.Contains(out, "pg_only") {
		t.Fatalf("db/migrations/sqlite/0001_init.sql should replace the shared file: exit %d %s", code, out)
	}
	writeFiles(t, map[string]string{"db/schema.sql": `CREATE TABLE desired (id INTEGER PRIMARY KEY);`})
	out, _, code = runCLI(t, "inspect", "schema", "--json")
	if code != 0 || !strings.Contains(out, `"desired"`) || strings.Contains(out, `"boards"`) {
		t.Fatalf("db/schema.sql should win: exit %d %s", code, out)
	}
}

func TestSchemaToolAppliesSharedAndSQLiteMigrations(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"db/migrations/001.sql":        `CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL);`,
		"db/migrations/sqlite/002.sql": `CREATE INDEX users_email ON users (email);`,
	})
	out, errOut, code := runCLI(t, "inspect", "schema", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	var res schemaResult
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res.Tables)
	want := `[{"name":"users","columns":[{"name":"id","type":"INTEGER","primary_key":true},{"name":"email","type":"TEXT","not_null":true}],"indexes":[{"name":"users_email","columns":["email"]}]}]`
	if string(b) != want {
		t.Fatalf("tables:\n%s\nwant:\n%s", b, want)
	}
}

func TestSchemaToolErrors(t *testing.T) {
	t.Chdir(t.TempDir())
	out, _, code := runCLI(t, "inspect", "schema", "--json")
	if code != 1 || !strings.Contains(out, `"code":"no_schema"`) {
		t.Fatalf("no schema at all: exit %d %s", code, out)
	}
	writeFiles(t, map[string]string{"db/migrations/0001_bad.sql": `CREATE TABLE x (id uuid DEFAULT gen_random_uuid(;`})
	out, _, code = runCLI(t, "inspect", "schema", "--json")
	if code != 1 || !strings.Contains(out, `"code":"migrations_failed"`) {
		t.Fatalf("bad migration: exit %d %s", code, out)
	}
}
