package sqlite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/sqlite"
)

var migrations = fstest.MapFS{
	"0002_posts.sql": {Data: []byte(`CREATE TABLE posts (id INTEGER PRIMARY KEY, user_id INTEGER NOT NULL REFERENCES users(id), title TEXT NOT NULL);`)},
	"0001_users.sql": {Data: []byte(`CREATE TABLE users (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
		INSERT INTO users (id, name) VALUES (1, 'seed');`)},
	"notes.txt": {Data: []byte("ignored")},
}

func TestOpenFileDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var fk, busy int
	var mode string
	if err := db.QueryRow(`PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
		t.Fatalf("foreign_keys = %d %v", fk, err)
	}
	if err := db.QueryRow(`PRAGMA busy_timeout`).Scan(&busy); err != nil || busy != 5000 {
		t.Fatalf("busy_timeout = %d %v", busy, err)
	}
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
		t.Fatalf("journal_mode = %q %v", mode, err)
	}
	if d := db.Describe(); d.Provider != "data.sqlite" || d.Settings["journal_mode"] != "wal" {
		t.Fatalf("describe = %+v", d)
	}
}

func TestOpenIsLazy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "never.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if matches, _ := filepath.Glob(path + "*"); len(matches) != 0 {
		t.Fatalf("Open touched the disk: %v", matches)
	}
}

func TestDescribeRedactsDSN(t *testing.T) {
	db, err := sqlite.Open("file:x.db?authtoken=hunter2-token")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, v := range db.Describe().Settings {
		if strings.Contains(v, "hunter2-token") {
			t.Fatalf("leaked: %q", v)
		}
	}
}

func TestMigrateDir(t *testing.T) {
	ctx := context.Background()
	db, _ := sqlite.Open(":memory:")
	defer db.Close()
	done, err := data.MigrateDir(ctx, db.DB, migrations)
	if err != nil || strings.Join(done, ",") != "0001_users,0002_posts" {
		t.Fatalf("done=%v err=%v", done, err)
	}
	done, err = data.MigrateDir(ctx, db.DB, migrations)
	if err != nil || len(done) != 0 {
		t.Fatalf("second run: done=%v err=%v", done, err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM fletch_schema_migrations`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("recorded %d %v", n, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("users %d %v (seed ran twice?)", n, err)
	}
	more := fstest.MapFS{"0003_more.sql": {Data: []byte(`ALTER TABLE users ADD COLUMN email TEXT;`)}}
	for k, v := range migrations {
		more[k] = v
	}
	if done, err = data.MigrateDir(ctx, db.DB, more); err != nil || len(done) != 1 || done[0] != "0003_more" {
		t.Fatalf("incremental: done=%v err=%v", done, err)
	}
}

func TestMigrateDirFailureRollsBackThatFileOnly(t *testing.T) {
	ctx := context.Background()
	db, _ := sqlite.Open(":memory:")
	defer db.Close()
	fsys := fstest.MapFS{
		"0001_ok.sql":   {Data: []byte(`CREATE TABLE a (id INTEGER);`)},
		"0002_bad.sql":  {Data: []byte(`CREATE TABLE b (id INTEGER); THIS IS NOT SQL;`)},
		"0003_skip.sql": {Data: []byte(`CREATE TABLE c (id INTEGER);`)},
	}
	done, err := data.MigrateDir(ctx, db.DB, fsys)
	if err == nil || !strings.Contains(err.Error(), "0002_bad") {
		t.Fatalf("err = %v", err)
	}
	if len(done) != 1 || done[0] != "0001_ok" {
		t.Fatalf("done = %v", done)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('b','c')`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("partial migration left tables: n=%d err=%v", n, err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM fletch_schema_migrations`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("recorded %d %v", n, err)
	}
}

func TestReadOnlyTx(t *testing.T) {
	ctx := context.Background()
	db, _ := sqlite.Open(filepath.Join(t.TempDir(), "ro.db"))
	defer db.Close()
	if _, err := data.MigrateDir(ctx, db.DB, migrations); err != nil {
		t.Fatal(err)
	}
	var name string
	err := data.ReadOnlyTx(ctx, db.DB, data.SQLite, func(ctx context.Context, tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT name FROM users WHERE id = 1`).Scan(&name)
	})
	if err != nil || name != "seed" {
		t.Fatalf("read: %q %v", name, err)
	}
	err = data.ReadOnlyTx(ctx, db.DB, data.SQLite, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users (name) VALUES ('nope')`)
		return err
	})
	if err == nil {
		t.Fatal("write succeeded in a read-only transaction")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO users (name) VALUES ('after')`); err != nil {
		t.Fatalf("connection stayed read-only after the transaction: %v", err)
	}
	var n int
	_ = db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	if n != 2 {
		t.Fatalf("users = %d", n)
	}
}

func TestReadOnlyTxPreservesExistingQueryOnly(t *testing.T) {
	ctx := context.Background()
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "ro.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA query_only = ON`); err != nil {
		t.Fatal(err)
	}
	err = data.ReadOnlyTx(ctx, db.DB, data.SQLite, func(ctx context.Context, tx *sql.Tx) error {
		var one int
		return tx.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
	})
	if err != nil {
		t.Fatal(err)
	}
	var qo int
	if err := db.QueryRowContext(ctx, `PRAGMA query_only`).Scan(&qo); err != nil || qo != 1 {
		t.Fatalf("query_only = %d %v, want 1", qo, err)
	}
}

func TestTemplateClonesAreIsolated(t *testing.T) {
	ctx := context.Background()
	tpl, err := sqlite.NewTemplate(ctx, migrations)
	if err != nil {
		t.Fatal(err)
	}
	a, b := tpl.Clone(t), tpl.Clone(t)
	if _, err := a.ExecContext(ctx, `INSERT INTO users (name) VALUES ('only-in-a')`); err != nil {
		t.Fatal(err)
	}
	count := func(db *sqlite.DB) int {
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count(a) != 2 || count(b) != 1 {
		t.Fatalf("a=%d b=%d", count(a), count(b))
	}
	if _, err := b.ExecContext(ctx, `INSERT INTO posts (user_id, title) VALUES (99, 'x')`); err == nil {
		t.Fatal("foreign keys not enforced in clone")
	}
	if tpl.Clone(t) == nil || count(tpl.Clone(t)) != 1 {
		t.Fatal("template was modified by a clone")
	}
}

func TestTemplateParallelSubtests(t *testing.T) {
	tpl, err := sqlite.NewTemplate(context.Background(), migrations)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			db := tpl.Clone(t)
			if _, err := db.Exec(`INSERT INTO users (name) VALUES ('x')`); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
}

func TestEmptyTemplate(t *testing.T) {
	tpl, err := sqlite.NewTemplate(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	db := tpl.Clone(t)
	if _, err := db.Exec(`CREATE TABLE t (x)`); err != nil {
		t.Fatal(err)
	}
}
