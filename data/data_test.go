package data_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/data"
)

func TestWithDB(t *testing.T) {
	if data.DB(context.Background()) != nil {
		t.Fatal("db on empty context")
	}
	db := new(sql.DB)
	if got := data.DB(data.WithDB(context.Background(), db)); got != db {
		t.Fatal("DB did not round-trip")
	}
}

func TestRedactDSN(t *testing.T) {
	cases := map[string][]string{
		"postgres://app:s3cr3t@db.example.com:5432/app?sslmode=require":  {"s3cr3t"},
		"postgres://app:p%40ss@db.example.com/app?password=other":        {"p%40ss", "other"},
		"postgresql://app@db.example.com/app?sslpassword=zzz&sslmode=ok": {"zzz"},
		"host=db user=app password=s3cr3t dbname=app sslmode=disable":    {"s3cr3t"},
		"host=db user=app password='my secret pw' dbname=app":            {"my secret pw", "secret pw"},
		"file:app.db?_pragma=busy_timeout(5000)&authtoken=abc123":        {"abc123"},
		"postgres://user:pa:ss@host/db":                                  {"pa:ss"},
	}
	for dsn, leaks := range cases {
		got := data.RedactDSN(dsn)
		for _, leak := range leaks {
			if strings.Contains(got, leak) {
				t.Errorf("RedactDSN(%q) = %q leaks %q", dsn, got, leak)
			}
		}
	}
	if got := data.RedactDSN("postgres://app:s3cr3t@db.example.com/app"); !strings.Contains(got, "app:") || !strings.Contains(got, "db.example.com") {
		t.Errorf("redaction removed non-secret parts: %q", got)
	}
	if got := data.RedactDSN("host=db dbname=app"); got != "host=db dbname=app" {
		t.Errorf("changed a secret-free DSN: %q", got)
	}
}

func TestMigrationsOrderAndValidation(t *testing.T) {
	fsys := fstest.MapFS{
		"0002_b.sql":   {Data: []byte("b")},
		"0001_a.sql":   {Data: []byte("a")},
		"README.md":    {Data: []byte("ignored")},
		"sub/0003.sql": {Data: []byte("nested is ignored")},
	}
	ms, err := data.Migrations(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 2 || ms[0].Version != "0001_a" || ms[1].Version != "0002_b" || ms[0].SQL != "a" {
		t.Fatalf("migrations = %+v", ms)
	}
	bad := fstest.MapFS{"x'; DROP TABLE y;--.sql": {Data: []byte("x")}}
	if _, err := data.Migrations(bad); err == nil {
		t.Fatal("unsafe file name accepted")
	}
}

func TestReadOnlyTxUnknownDialect(t *testing.T) {
	err := data.ReadOnlyTx(context.Background(), nil, "mysql", func(context.Context, *sql.Tx) error { return nil })
	if err == nil {
		t.Fatal("unknown dialect accepted")
	}
}

func TestDialectMigrations(t *testing.T) {
	fsys := fstest.MapFS{
		"0001_init.sql":            {Data: []byte("shared init")},
		"0002_users.sql":           {Data: []byte("shared users")},
		"postgres/0001_init.sql":   {Data: []byte("pg init")},
		"postgres/0003_jsonb.sql":  {Data: []byte("pg jsonb")},
		"sqlite/0002_users.sql":    {Data: []byte("lite users")},
		"sqlite/README.md":         {Data: []byte("ignored")},
		"postgres/nested/0009.sql": {Data: []byte("nested is ignored")},
	}
	got := func(d data.Dialect) string {
		t.Helper()
		ms, err := data.DialectMigrations(fsys, d)
		if err != nil {
			t.Fatal(err)
		}
		var parts []string
		for _, m := range ms {
			parts = append(parts, m.Version+"="+m.SQL)
		}
		return strings.Join(parts, ",")
	}
	if g, w := got(data.Postgres), "0001_init=pg init,0002_users=shared users,0003_jsonb=pg jsonb"; g != w {
		t.Errorf("postgres: %s, want %s", g, w)
	}
	if g, w := got(data.SQLite), "0001_init=shared init,0002_users=lite users"; g != w {
		t.Errorf("sqlite: %s, want %s", g, w)
	}
	if g, w := got(""), "0001_init=shared init,0002_users=shared users"; g != w {
		t.Errorf("no dialect: %s, want %s", g, w)
	}

	flat := fstest.MapFS{"0001_a.sql": {Data: []byte("a")}}
	if ms, err := data.DialectMigrations(flat, data.Postgres); err != nil || len(ms) != 1 || ms[0].SQL != "a" {
		t.Fatalf("flat dir without dialect subdir: %+v %v", ms, err)
	}
	onlyDialect := fstest.MapFS{"sqlite/0001_a.sql": {Data: []byte("a")}}
	if ms, err := data.DialectMigrations(onlyDialect, data.SQLite); err != nil || len(ms) != 1 || ms[0].Version != "0001_a" {
		t.Fatalf("dialect subdir only: %+v %v", ms, err)
	}
	bad := fstest.MapFS{"sqlite/x;y.sql": {Data: []byte("x")}}
	if _, err := data.DialectMigrations(bad, data.SQLite); err == nil {
		t.Fatal("unsafe file name in dialect subdir accepted")
	}
}

type unknownDriver struct{}

func (unknownDriver) Open(string) (driver.Conn, error) { return nil, errors.New("no connections") }

func TestDialectOfUnknownDriver(t *testing.T) {
	sql.Register("fletch-unknown", unknownDriver{})
	db, err := sql.Open("fletch-unknown", "")
	if err != nil {
		t.Fatal(err)
	}
	if d := data.DialectOf(db); d != "" {
		t.Fatalf("DialectOf(unknown driver) = %q", d)
	}
}
