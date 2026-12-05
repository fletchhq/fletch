package fletch

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/data/sqlite"
)

func TestDevAXSchemaAndDBConnections(t *testing.T) {
	withDevAX(t)
	file := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, q := range []string{`CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL)`, `CREATE INDEX notes_body ON notes (body)`, `CREATE TABLE tags (name TEXT)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	app := New(WithDB(db.DB))
	const local, js = "127.0.0.1:5555", "application/json"

	code, body := callAX(app, "schema", `{"table":"notes"}`, local, js)
	var s liveSchema
	if code != 200 || json.Unmarshal([]byte(body), &s) != nil || !s.Live || s.Dialect != "sqlite" || len(s.Tables) != 1 {
		t.Fatalf("schema: %d %s", code, body)
	}
	notes := s.Tables[0]
	if notes.Name != "notes" || len(notes.Columns) != 2 || !notes.Columns[0].PK || notes.Columns[1].Nullable || len(notes.Indexes) != 1 || notes.Indexes[0].Name != "notes_body" {
		t.Fatalf("notes = %+v", notes)
	}
	if code, body := callAX(app, "schema", `{}`, local, js); code != 200 || !strings.Contains(body, `"tags"`) {
		t.Fatalf("all tables: %d %s", code, body)
	}
	if code, body := callAX(app, "schema", `{"table":"nope"}`, local, js); code != 400 || !strings.Contains(body, "unknown_table") {
		t.Fatalf("unknown table: %d %s", code, body)
	}
	if code, body := callAX(New(), "schema", `{}`, local, js); code != 400 || !strings.Contains(body, "no_database") {
		t.Fatalf("no database: %d %s", code, body)
	}

	code, body = callAX(app, "db_connections", `{}`, local, js)
	var conns []ax.DBConnection
	if code != 200 || json.Unmarshal([]byte(body), &conns) != nil || len(conns) != 1 {
		t.Fatalf("db_connections: %d %s", code, body)
	}
	if c := conns[0]; c.Role != "primary" || c.Driver != "sqlite" || !strings.HasSuffix(c.DSN, "app.db") || c.Pool == nil {
		t.Fatalf("primary = %+v", c)
	}
	if got := app.Inspect().DBConnections; len(got) != 1 || got[0].DSN != conns[0].DSN {
		t.Fatalf("inspect report = %+v", got)
	}
}

// fakePgx has the shape of a pgxpool.Pool as connString reads it.
type fakePgx struct{ dsn string }
type fakePgxConfig struct{ dsn string }

func (p *fakePgx) Config() *fakePgxConfig   { return &fakePgxConfig{p.dsn} }
func (c *fakePgxConfig) ConnString() string { return c.dsn }
func (p *fakePgxPool) Pool() *fakePgx {
	return &fakePgx{"postgres://app:hunter2@db.internal/app?sslmode=require"}
}
func (p *fakePgxPool) ReplicaPool() *fakePgx {
	return &fakePgx{"host=replica user=app password=hunter3 dbname=app"}
}
func (p *fakePgxPool) Replica() *sql.DB { return p.replica }
func (p *fakePgxPool) StdDB() *sql.DB   { return p.primary }

type fakePgxPool struct{ primary, replica *sql.DB }

func TestDBConnectionsRedactPoolDSNs(t *testing.T) {
	open := func() *sql.DB {
		db, err := sqlite.Open(filepath.Join(t.TempDir(), "x.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db.DB
	}
	app := New(WithPgxPool(&fakePgxPool{primary: open(), replica: open()}))
	conns := app.Inspect().DBConnections
	if len(conns) != 2 || conns[0].Role != "primary" || conns[1].Role != "replica" {
		t.Fatalf("connections = %+v", conns)
	}
	for _, c := range conns {
		if strings.Contains(c.DSN, "hunter") || c.DSN == "" || c.Pool == nil {
			t.Errorf("%s DSN %q", c.Role, c.DSN)
		}
	}
	if !strings.HasPrefix(conns[0].DSN, "postgres://app:") || !strings.Contains(conns[1].DSN, "host=replica") {
		t.Errorf("redaction lost the rest of the DSN: %+v", conns)
	}
	if got := New().Inspect().DBConnections; got != nil {
		t.Errorf("an app without a database reports %+v", got)
	}
}
