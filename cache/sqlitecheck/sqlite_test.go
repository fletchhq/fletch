package sqlitecheck

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/cache/cachetest"
	_ "modernc.org/sqlite"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "c.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestSQLite(t *testing.T) {
	cachetest.Run(t, func(t *testing.T, now func() time.Time) cache.Cache {
		return cache.SQLite(openDB(t), cache.WithSQLiteClock(now))
	})
}

func TestSQLiteCustomTable(t *testing.T) {
	db := openDB(t)
	c := cache.SQLite(db, cache.WithTable("my_cache"))
	if err := c.Set(t.Context(), "k", []byte("v"), 0); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM my_cache`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if d := c.Describe(); d.Provider != "cache.sqlite" {
		t.Fatalf("provider %q", d.Provider)
	}
	if _, _, err := cache.SQLite(db, cache.WithTable("x; DROP TABLE y")).Get(t.Context(), "k"); err == nil {
		t.Fatal("unsafe table name accepted")
	}
}
