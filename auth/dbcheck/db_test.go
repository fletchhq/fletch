package dbcheck

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/authtest"
	_ "modernc.org/sqlite"
)

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := "file:" + filepath.Join(t.TempDir(), "s.db") + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func TestDBSessions(t *testing.T) {
	authtest.RunSessions(t, func(t *testing.T, now func() time.Time) auth.SessionStore {
		return auth.DBSessions(openDB(t), auth.WithClock(now))
	})
}

func TestDBUserSessions(t *testing.T) {
	authtest.RunUserSessions(t, func(t *testing.T, now func() time.Time) auth.UserSessionStore {
		return auth.DBSessions(openDB(t), auth.WithClock(now)).(auth.UserSessionStore)
	})
}

func TestDBSessionsCreatesTableLazily(t *testing.T) {
	db := openDB(t)
	s := auth.DBSessions(db)
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'fletch_sessions'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("constructor created the table: n=%d err=%v", n, err)
	}
	if err := s.Save(t.Context(), auth.Session{ID: "a", Subject: "u"}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM fletch_sessions`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if s.Describe().Provider != "auth.dbsessions" {
		t.Fatal("provider")
	}
	if _, err := auth.DBSessions(db, auth.WithTable("a b")).Load(t.Context(), "x"); err == nil {
		t.Fatal("unsafe table accepted")
	}
}

func TestDBSessionToucher(t *testing.T) {
	authtest.RunSessionToucher(t, func(t *testing.T, now func() time.Time) auth.SessionStore {
		return auth.DBSessions(openDB(t), auth.WithClock(now))
	})
}

func TestDBSessionPruner(t *testing.T) {
	authtest.RunSessionPruner(t, func(t *testing.T, now func() time.Time) auth.SessionStore {
		return auth.DBSessions(openDB(t), auth.WithClock(now))
	})
}

func TestDBSessionManager(t *testing.T) {
	authtest.RunSessionManager(t, func(t *testing.T, now func() time.Time) auth.SessionStore {
		return auth.DBSessions(openDB(t), auth.WithClock(now))
	})
}

// A table made before the session metadata columns keeps its rows and gains
// the columns on first use.
func TestDBSessionsAddsColumnsToOldTable(t *testing.T) {
	db := openDB(t)
	if _, err := db.Exec(`CREATE TABLE fletch_sessions (id TEXT PRIMARY KEY, subject TEXT NOT NULL, data BLOB, expires_at BIGINT)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO fletch_sessions VALUES ('old', 'u', '{"k":"v"}', NULL)`); err != nil {
		t.Fatal(err)
	}
	for i := range 2 {
		s := auth.DBSessions(db)
		got, err := s.Load(t.Context(), "old")
		if err != nil || got.Subject != "u" || got.Data["k"] != "v" || !got.CreatedAt.IsZero() || got.IP != "" {
			t.Fatalf("run %d: old row = %+v, %v", i, got, err)
		}
		if err := s.Save(t.Context(), auth.Session{ID: "new", Subject: "u", IP: "192.0.2.1", CreatedAt: time.Unix(10, 0).UTC()}); err != nil {
			t.Fatal(err)
		}
		got, err = s.Load(t.Context(), "new")
		if err != nil || got.IP != "192.0.2.1" || !got.CreatedAt.Equal(time.Unix(10, 0).UTC()) {
			t.Fatalf("run %d: new row = %+v, %v", i, got, err)
		}
	}
}
