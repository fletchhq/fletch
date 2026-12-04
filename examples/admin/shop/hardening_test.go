package shop_test

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/testkit"
)

// racyDB commits another writer's update to product 1 right after the
// first products query that runs once it is armed, the interleaving a
// concurrent save produces between two reads of one form load.
type racyDB struct {
	nock.DB
	std   *sql.DB
	d     nock.Dialect
	mu    sync.Mutex
	armed bool
}

func (r *racyDB) arm() { r.mu.Lock(); r.armed = true; r.mu.Unlock() }

func (r *racyDB) QueryRows(ctx context.Context, query string, args []any, fn func(nock.RowScanner) error) error {
	rows, err := r.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	for rows.Next() {
		if err := fn(rows); err != nil {
			rows.Close()
			return err
		}
	}
	if err := rows.Close(); err != nil {
		return err
	}
	r.mu.Lock()
	fire := r.armed && strings.Contains(query, `"products"`)
	r.armed = r.armed && !fire
	r.mu.Unlock()
	if fire {
		q := `UPDATE products SET name = 'Theirs', updated_at = ? WHERE id = 1`
		if r.d == nock.Postgres {
			q = strings.Replace(q, "?", "$1", 1)
		}
		if _, err := r.std.ExecContext(ctx, q, "2026-12-03 10:00:00+00:00"); err != nil {
			return err
		}
	}
	return nil
}

func TestFormLoadReadsRowAndVersionTogether(t *testing.T) {
	backends(t, func(t *testing.T, e *env) {
		racy := &racyDB{DB: e.db, std: e.sql, d: e.d}
		panel, err := shop.NewPanel(e.sql, e.d, admin.WithDB(racy),
			admin.WithSubject(admintest.Subjects(subjects)), admin.WithSubjectTTL(0))
		if err != nil {
			t.Fatal(err)
		}
		csrf, _ := fletch.CSRF([]byte(csrfSecret))
		app := fletch.New(fletch.WithNock(e.db), fletch.WithAuth(admintest.Auth()))
		app.Use(csrf)
		if err := fletch.MountAdmin(app, panel); err != nil {
			t.Fatal(err)
		}
		c := admintest.New(t, app.Handler()).As("max")
		racy.arm()
		l := c.Live("/admin/products/1/edit")
		if strings.Contains(l.HTML, "Theirs") {
			t.Fatal("the racing write landed before the form read the row")
		}
		f := l.Push("form.save", map[string]any{"name": "Mine", "sku": "ANC-1", "status": "active", "category": "fasteners", "price_cents": "12.50", "stock": "120", "active": "true"})
		if !strings.Contains(f.Raw, "changed by someone else") {
			t.Fatalf("a save over a newer commit was not refused: %.600s", f.Raw)
		}
		if got := e.scalar(`SELECT name FROM products WHERE id = 1`); got != "Theirs" {
			t.Fatalf("the save overwrote the newer commit: %q", got)
		}
	})
}

func TestNockState(t *testing.T) {
	var next diff.Schema
	for _, td := range admin.Tables {
		next.Tables = append(next.Tables, td.Spec())
	}
	migrate := func(t *testing.T, std *sql.DB, d diff.Dialect) {
		res, err := diff.Generate(&diff.Schema{}, &next, diff.Options{Dialect: d})
		if err != nil {
			t.Fatal(err)
		}
		for _, stmt := range strings.Split(res.Up, ";") {
			var lines []string
			for _, ln := range strings.Split(stmt, "\n") {
				if s := strings.TrimSpace(ln); s != "" && !strings.HasPrefix(s, "--") {
					lines = append(lines, ln)
				}
			}
			if len(lines) == 0 {
				continue
			}
			if _, err := std.Exec(strings.Join(lines, "\n")); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
	}
	t.Run("sqlite", func(t *testing.T) {
		admintest.StateStoreSuite(t, func(t *testing.T) admin.StateStore {
			db := sqlite.Memory(t)
			migrate(t, db.StdDB(), diff.SQLite)
			return admin.NockState(db)
		})
	})
	t.Run("postgres", func(t *testing.T) {
		admintest.StateStoreSuite(t, func(t *testing.T) admin.StateStore {
			std := testkit.Postgres(t)
			migrate(t, std, diff.Postgres)
			return admin.NockState(nock.Wrap(std, nock.Postgres))
		})
	})
}

// sessionAuth is admintest.Auth with a session per user, the way
// auth.SessionCookie binds Live sessions to its session id.
type sessionAuth struct{ auth.Authenticator }

func (sessionAuth) BindingKey(r *http.Request) string {
	if u := r.Header.Get(admintest.UserHeader); u != "" {
		return "sess-" + u
	}
	return ""
}

func TestLogoutEndsAdminLiveSessions(t *testing.T) {
	db := sqlite.Memory(t)
	ctx := context.Background()
	if err := shop.Migrate(ctx, db.StdDB(), nock.SQLite); err != nil {
		t.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		t.Fatal(err)
	}
	panel, err := shop.NewPanel(db.StdDB(), nock.SQLite, admin.WithSubject(admintest.Subjects(subjects)))
	if err != nil {
		t.Fatal(err)
	}
	csrf, _ := fletch.CSRF([]byte(csrfSecret))
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(sessionAuth{admintest.Auth()}))
	app.Use(csrf)
	if err := fletch.MountAdmin(app, panel); err != nil {
		t.Fatal(err)
	}
	c := admintest.New(t, app.Handler())
	c.As("max").Live("/admin/products/1/edit")
	c.As("olive").Live("/admin/orders")
	if n := app.EvictLiveBinding("sess-max"); n != 1 {
		t.Fatalf("logging max out ended %d admin Live sessions, want 1", n)
	}
	if n := app.EvictLiveBinding("sess-max"); n != 0 {
		t.Fatalf("second eviction ended %d sessions", n)
	}
}
