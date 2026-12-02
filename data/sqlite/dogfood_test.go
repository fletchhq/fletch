package sqlite_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch/data"
	"github.com/fletchhq/fletch/data/sqlite"
)

func noHang(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func memoryWithItems(t *testing.T) *sqlite.DB {
	t.Helper()
	db, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
		INSERT INTO items (name) VALUES ('a'), ('b');`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestOpenMemoryDatabasesAreIsolated(t *testing.T) {
	a := memoryWithItems(t)
	b, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var n int
	if err := b.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'items'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("second :memory: sees the first one's table: n=%d err=%v", n, err)
	}
	if err := a.QueryRow(`SELECT COUNT(*) FROM items`).Scan(&n); err != nil || n != 2 {
		t.Fatalf("items = %d %v", n, err)
	}
}

func TestOpenMemoryQueryWhileRowsAreOpen(t *testing.T) {
	db := memoryWithItems(t)
	ctx := noHang(t)
	rows, err := db.QueryContext(ctx, `SELECT id FROM items ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		var name string
		if err := db.QueryRowContext(ctx, `SELECT name FROM items WHERE id = ?`, id).Scan(&name); err != nil {
			t.Fatalf("nested query while rows are open: %v", err)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenMemoryReadWhileTxIsOpen(t *testing.T) {
	db := memoryWithItems(t)
	ctx := noHang(t)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO items (name) VALUES ('c')`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n); err != nil {
		t.Fatalf("read on db while a transaction is open: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("after commit: %d %v", n, err)
	}
}

func TestOpenSharedCacheMemoryURIsArePooled(t *testing.T) {
	for _, dsn := range []string{"file::memory:?cache=shared", "file:dogfood_shared?mode=memory&cache=shared"} {
		t.Run(dsn, func(t *testing.T) {
			db, err := sqlite.Open(dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if got := db.Stats().MaxOpenConnections; got != sqlite.MemoryConns {
				t.Fatalf("MaxOpenConnections = %d, want %d", got, sqlite.MemoryConns)
			}
			ctx := noHang(t)
			if _, err := db.ExecContext(ctx, `CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);
				INSERT INTO items (name) VALUES ('a'), ('b');`); err != nil {
				t.Fatal(err)
			}
			rows, err := db.QueryContext(ctx, `SELECT id FROM items ORDER BY id`)
			if err != nil {
				t.Fatal(err)
			}
			defer rows.Close()
			for rows.Next() {
				var id int
				if err := rows.Scan(&id); err != nil {
					t.Fatal(err)
				}
				var name string
				if err := db.QueryRowContext(ctx, `SELECT name FROM items WHERE id = ?`, id).Scan(&name); err != nil {
					t.Fatalf("nested query while rows are open: %v", err)
				}
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}

			other, err := sqlite.Open(dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer other.Close()
			var n int
			if err := other.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n); err != nil || n != 2 {
				t.Fatalf("a second Open of the shared DSN sees %d rows, err %v", n, err)
			}
		})
	}
}

func TestOpenFileReadWhileTxAndRowsAreOpen(t *testing.T) {
	db, err := sqlite.Open(filepath.Join(t.TempDir(), "app.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := noHang(t)
	if _, err := db.ExecContext(ctx, `CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT); INSERT INTO items (name) VALUES ('a')`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO items (name) VALUES ('b')`); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, `SELECT id FROM items`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("read while tx and rows are open: %d %v", n, err)
	}
}

func TestTemplateCloneAllowsNestedQueries(t *testing.T) {
	ctx := context.Background()
	tmpl, err := sqlite.NewTemplate(ctx, migrations)
	if err != nil {
		t.Fatal(err)
	}
	db := tmpl.Clone(t)
	ctx = noHang(t)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO users (name) VALUES ('ann')`); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := db.QueryRowContext(ctx, `SELECT name FROM users WHERE id = 1`).Scan(&name); err != nil || name != "seed" {
		t.Fatalf("clone lost the template or hangs: %q %v", name, err)
	}
}

func TestOpenWritesTimesInSQLiteLayout(t *testing.T) {
	for _, dsn := range []string{":memory:", filepath.Join(t.TempDir(), "t.db")} {
		db, err := sqlite.Open(dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`CREATE TABLE ev (at TIMESTAMP NOT NULL)`); err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 12, 2, 11, 52, 36, 5418000, time.UTC)
		if _, err := db.Exec(`INSERT INTO ev (at) VALUES (?)`, at); err != nil {
			t.Fatal(err)
		}
		var raw string
		if err := db.QueryRow(`SELECT CAST(at AS TEXT) FROM ev`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if raw != "2026-12-02 11:52:36.005418+00:00" {
			t.Fatalf("%s: stored %q", dsn, raw)
		}
		var day string
		if err := db.QueryRow(`SELECT date(at) FROM ev`).Scan(&day); err != nil || day != "2026-12-02" {
			t.Fatalf("%s: SQLite cannot read the stored time: %q %v", dsn, day, err)
		}
		var back time.Time
		if err := db.QueryRow(`SELECT at FROM ev`).Scan(&back); err != nil || !back.Equal(at) {
			t.Fatalf("%s: read back %v %v", dsn, back, err)
		}
		if got := db.Describe().Settings["time_format"]; got != "sqlite" {
			t.Fatalf("describe time_format = %q", got)
		}
	}
}

func TestTimeFormatOptionAndDSNWin(t *testing.T) {
	at := time.Date(2026, 12, 2, 11, 52, 36, 0, time.UTC)
	stored := func(db *sqlite.DB) string {
		t.Helper()
		defer db.Close()
		var s string
		if err := db.QueryRow(`SELECT CAST(? AS TEXT)`, at).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	db, err := sqlite.OpenWithOptions(":memory:", sqlite.WithTimeFormat("datetime"))
	if err != nil {
		t.Fatal(err)
	}
	if s := stored(db); s != "2026-12-02 11:52:36" {
		t.Errorf("WithTimeFormat(datetime) stored %q", s)
	}
	db, err = sqlite.OpenWithOptions(":memory:", sqlite.WithTimeFormat(""))
	if err != nil {
		t.Fatal(err)
	}
	if s := stored(db); s != at.String() {
		t.Errorf("WithTimeFormat(\"\") stored %q, want Go's %q", s, at.String())
	}
	path := filepath.Join(t.TempDir(), "x.db")
	db, err = sqlite.Open("file:" + path + "?_time_format=datetime")
	if err != nil {
		t.Fatal(err)
	}
	if s := stored(db); s != "2026-12-02 11:52:36" {
		t.Errorf("DSN _time_format lost: %q", s)
	}
}

func TestOldGoStringTimesStillScan(t *testing.T) {
	db := memoryWithItems(t)
	if _, err := db.Exec(`CREATE TABLE ev (at TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	old := "2026-12-02 11:52:36.005418 +0000 UTC"
	if _, err := db.Exec(`INSERT INTO ev (at) VALUES (?), ('2026-12-02T10:00:00Z')`, old); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT at FROM ev ORDER BY rowid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var got []time.Time
	for rows.Next() {
		var at time.Time
		if err := rows.Scan(&at); err != nil {
			t.Fatalf("existing value no longer scans: %v", err)
		}
		got = append(got, at)
	}
	if len(got) != 2 || got[0].Hour() != 11 || got[1].Hour() != 10 {
		t.Fatalf("got %v", got)
	}
}

func TestAggregateTimestampScansWithDataTime(t *testing.T) {
	db := memoryWithItems(t)
	if _, err := db.Exec(`CREATE TABLE offers (received_at TIMESTAMP NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	first := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for _, at := range []time.Time{first.Add(2 * time.Hour), first, first.Add(time.Hour)} {
		if _, err := db.Exec(`INSERT INTO offers (received_at) VALUES (?)`, at); err != nil {
			t.Fatal(err)
		}
	}
	var std sql.NullTime
	if err := db.QueryRow(`SELECT MIN(received_at) FROM offers`).Scan(&std); err == nil {
		t.Fatal("sql.NullTime now scans MIN(); the repro no longer needs data.NullTime")
	}
	var min data.NullTime
	if err := db.QueryRow(`SELECT MIN(received_at) FROM offers`).Scan(&min); err != nil || !min.Valid || !min.Time.Equal(first) {
		t.Fatalf("MIN = %+v %v", min, err)
	}
	var max data.Time
	if err := db.QueryRow(`SELECT MAX(received_at) FROM offers`).Scan(&max); err != nil || !max.Equal(first.Add(2*time.Hour)) {
		t.Fatalf("MAX = %v %v", max, err)
	}
	var none data.NullTime
	if err := db.QueryRow(`SELECT MIN(received_at) FROM offers WHERE 0`).Scan(&none); err != nil || none.Valid {
		t.Fatalf("MIN of nothing = %+v %v", none, err)
	}
}

func TestMigrateDirUsesSQLiteSubdirectory(t *testing.T) {
	db := memoryWithItems(t)
	if d := data.DialectOf(db.DB); d != data.SQLite {
		t.Fatalf("DialectOf = %q", d)
	}
	fsys := fstest.MapFS{
		"0001_shared.sql":         {Data: []byte(`CREATE TABLE shared (id INTEGER);`)},
		"sqlite/0002_kv.sql":      {Data: []byte(`CREATE TABLE kv (id INTEGER PRIMARY KEY, doc TEXT);`)},
		"postgres/0002_kv.sql":    {Data: []byte(`CREATE TABLE kv (id BIGINT GENERATED ALWAYS AS IDENTITY, doc JSONB);`)},
		"postgres/0003_extra.sql": {Data: []byte(`THIS IS NOT SQLITE;`)},
	}
	done, err := data.MigrateDir(context.Background(), db.DB, fsys)
	if err != nil || strings.Join(done, ",") != "0001_shared,0002_kv" {
		t.Fatalf("done=%v err=%v", done, err)
	}
}

func TestNamedMemoryDBContainingPragmaNameStillEnablesReadUncommitted(t *testing.T) {
	db, err := sqlite.Open("file:read_uncommitted_demo?mode=memory&cache=shared")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ru int
	if err := db.QueryRow(`PRAGMA read_uncommitted`).Scan(&ru); err != nil || ru != 1 {
		t.Fatalf("PRAGMA read_uncommitted = %d, err = %v; want 1", ru, err)
	}
	if _, err := db.Exec(`CREATE TABLE items (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO items (id) VALUES (1)`); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&n); err != nil {
		t.Fatalf("nested read blocked: %v", err)
	}
}

func TestExplicitWhitespaceReadUncommittedOptOutPreserved(t *testing.T) {
	db, err := sqlite.Open("file:qa_optout?mode=memory&cache=shared&_pragma=read_uncommitted%20%3D%200")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ru int
	if err := db.QueryRow(`PRAGMA read_uncommitted`).Scan(&ru); err != nil || ru != 0 {
		t.Fatalf("PRAGMA read_uncommitted = %d, err = %v; want 0", ru, err)
	}
}
