package postgres_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"database/sql"

	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/postgres"
)

func TestOpenDoesNoIOAndRedacts(t *testing.T) {
	start := time.Now()
	db, err := postgres.Open("postgres://app:s3cr3t-pw@192.0.2.1:5432/appdb?sslmode=disable&application_name=x")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if time.Since(start) > time.Second {
		t.Fatal("Open appeared to dial")
	}
	d := db.Describe()
	if d.Provider != "data.postgres" || d.Settings["host"] != "192.0.2.1" || d.Settings["database"] != "appdb" || d.Settings["user"] != "app" {
		t.Fatalf("describe = %+v", d)
	}
	for k, v := range d.Settings {
		if strings.Contains(v, "s3cr3t-pw") {
			t.Fatalf("setting %q leaks the password: %q", k, v)
		}
	}
	if d.Settings["password"] != data.Redacted {
		t.Fatalf("password setting = %q", d.Settings["password"])
	}
}

func TestKeyValueDSNRedacts(t *testing.T) {
	db, err := postgres.Open("host=192.0.2.1 user=app password='my secret pw' dbname=appdb sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for k, v := range db.Describe().Settings {
		if strings.Contains(v, "my secret pw") || strings.Contains(v, "secret pw") {
			t.Fatalf("setting %q leaks: %q", k, v)
		}
	}
}

func TestInvalidDSNErrorDoesNotLeak(t *testing.T) {
	for _, dsn := range []string{"postgres://app:leak-me@host:notaport/db", "host=h password=leak-me port=abc"} {
		_, err := postgres.Open(dsn)
		if err == nil {
			t.Fatalf("accepted %q", dsn)
		}
		if strings.Contains(err.Error(), "leak-me") {
			t.Fatalf("error leaks the password: %v", err)
		}
	}
}

func TestIntegration(t *testing.T) {
	dsn := os.Getenv("FLETCH_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set FLETCH_TEST_POSTGRES_DSN to run against a real Postgres")
	}
	ctx := context.Background()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	_, _ = db.ExecContext(ctx, `DROP TABLE IF EXISTS fletch_it_a, fletch_schema_migrations`)
	fsys := fstest.MapFS{"0001_a.sql": {Data: []byte(`CREATE TABLE fletch_it_a (id INT); INSERT INTO fletch_it_a VALUES (1);`)}}
	if done, err := data.MigrateDir(ctx, db.DB, fsys); err != nil || len(done) != 1 {
		t.Fatalf("done=%v err=%v", done, err)
	}
	err = data.ReadOnlyTx(ctx, db.DB, data.Postgres, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO fletch_it_a VALUES (2)`)
		return err
	})
	if err == nil {
		t.Fatal("write succeeded in a read-only transaction")
	}
	_, _ = db.ExecContext(ctx, `DROP TABLE fletch_it_a, fletch_schema_migrations`)
}

func TestDialectOfPgx(t *testing.T) {
	db, err := postgres.Open("postgres://app@127.0.0.1:1/app?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if d := data.DialectOf(db.DB); d != data.Postgres {
		t.Fatalf("DialectOf = %q", d)
	}
}
