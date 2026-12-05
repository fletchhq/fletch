package shop_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/testkit"
)

type memosTable struct {
	ID        nock.Col[int64]
	Title     nock.Col[string]
	DeletedAt nock.Col[time.Time]
}

func (memosTable) TableName() string { return "memos" }

var memos = memosTable{
	ID:        nock.NewCol[int64]("memos", "id"),
	Title:     nock.NewCol[string]("memos", "title"),
	DeletedAt: nock.NewCol[time.Time]("memos", "deleted_at"),
}

type memo struct {
	ID        int64
	Title     string
	DeletedAt *time.Time
}

const memoTrashed = "Zebra ledger"

func TestNockRepoSoftDeletesThroughThePanel(t *testing.T) {
	t.Run("sqlite", func(t *testing.T) { memoSoftDeletes(t, sqlite.Memory(t), nock.SQLite) })
	t.Run("postgres", func(t *testing.T) { memoSoftDeletes(t, nock.Wrap(testkit.Postgres(t), nock.Postgres), nock.Postgres) })
}

func memoSoftDeletes(t *testing.T, db nock.DB, d nock.Dialect) {
	t.Helper()
	ctx := context.Background()
	ddl := `CREATE TABLE memos (id INTEGER PRIMARY KEY, title TEXT NOT NULL, deleted_at TIMESTAMP)`
	if d == nock.Postgres {
		ddl = `CREATE TABLE memos (id BIGINT PRIMARY KEY, title TEXT NOT NULL, deleted_at TIMESTAMPTZ)`
	}
	if _, err := nock.Exec(ctx, db, nock.Raw(ddl)); err != nil {
		t.Fatal(err)
	}
	gone := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for id, title := range map[int64]string{1: "Alpha memo", 2: memoTrashed, 3: "Gamma memo"} {
		q := nock.Insert(memos).Values(memos.ID.Set(id), memos.Title.Set(title))
		if id == 2 {
			q = nock.Insert(memos).Values(memos.ID.Set(id), memos.Title.Set(title), memos.DeletedAt.Set(gone))
		}
		if _, err := nock.Exec(ctx, db, q); err != nil {
			t.Fatal(err)
		}
	}

	repo := admin.NockRepo[memo](memos, memos.ID, admin.SoftDelete(memos.DeletedAt), admin.Unscoped())
	pol, err := rbac.NewPolicy(
		rbac.Role{Name: "owner", Permissions: []rbac.Permission{"*"}},
		rbac.Role{Name: "clerk", Permissions: []rbac.Permission{"admin:access", "memo:list", "memo:view", "memo:delete"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	rec := &audit.MemoryRecorder{}
	panel := admin.New("admin", admin.WithDB(db), admin.WithAuth(admintest.Auth()), admin.WithPolicy(pol),
		admin.WithSubject(admintest.Subjects(map[string]rbac.Subject{"olive": {Roles: []string{"owner"}}, "cleo": {Roles: []string{"clerk"}}})),
		admin.WithCSRFSecret([]byte(csrfSecret)), admin.WithAudit(rec), admin.WithState(admin.MemoryState()))
	if err := panel.Register(admin.NewResource("memos", repo, admin.WithSoftDeletes()).
		Key(func(m *memo) int64 { return m.ID }).
		Title(func(m *memo) string { return m.Title }).
		Fields(admin.Text("title", admin.Get(func(m *memo) string { return m.Title })).Searchable())); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range panel.Routes() {
		mux.Handle(r.Prefix, r.Handler)
	}
	c := admintest.New(t, mux)
	olive, cleo := c.As("olive"), c.As("cleo")
	state := func(id int64) (exists, trashed bool) {
		t.Helper()
		m, err := nock.One[memo](ctx, db, nock.Select().From(memos).Where(memos.ID.Eq(id)))
		if err != nil {
			return false, false
		}
		return true, m.DeletedAt != nil
	}

	for _, path := range []string{"/admin/memos", "/admin/memos?q=zeb", "/admin/memos/export.csv"} {
		if body := olive.Get(path).Body; strings.Contains(body, memoTrashed) {
			t.Errorf("GET %s leaks the trashed row", path)
		}
	}
	if res := olive.Get("/admin/memos/2"); res.Status != http.StatusNotFound {
		t.Errorf("trashed detail without the scope = %d", res.Status)
	}
	only := olive.Get("/admin/memos?f.trashed=only").Body
	if !strings.Contains(only, memoTrashed) || strings.Contains(only, "Alpha memo") || !strings.Contains(only, "/admin/memos/2?trashed=1") {
		t.Error("Only trashed is wrong")
	}
	with := olive.Get("/admin/memos?f.trashed=with").Body
	if !strings.Contains(with, memoTrashed) || !strings.Contains(with, "Alpha memo") || !strings.Contains(with, "/admin/memos/2?trashed=1") || strings.Contains(with, "/admin/memos/1?trashed=1") {
		t.Error("With trashed does not mark exactly the trashed row")
	}
	if res := olive.Get("/admin/memos/2?trashed=1"); res.Status != http.StatusOK || !strings.Contains(res.Body, "In the trash") {
		t.Errorf("trashed detail = %d", res.Status)
	}

	res := cleo.Post("/admin/memos/1/delete", nil)
	if res.Status != http.StatusSeeOther {
		t.Fatalf("delete = %d %s", res.Status, res.Body)
	}
	if exists, trashed := state(1); !exists || !trashed {
		t.Fatalf("delete: exists=%v trashed=%v, want a trashed row", exists, trashed)
	}
	for _, key := range []string{"restore", "force_delete"} {
		if res := cleo.Post("/admin/memos/1/actions/"+key, nil); res.Status != http.StatusForbidden {
			t.Errorf("clerk %s = %d, want 403", key, res.Status)
		}
	}
	if res := olive.Post("/admin/memos/3/actions/force_delete", nil); res.Status != http.StatusNotFound {
		t.Errorf("force delete of a live row = %d, want 404", res.Status)
	}

	if res := olive.Post("/admin/memos/1/actions/restore", nil); res.Status != http.StatusSeeOther {
		t.Fatalf("restore = %d %s", res.Status, res.Body)
	}
	if exists, trashed := state(1); !exists || trashed {
		t.Fatalf("restore: exists=%v trashed=%v", exists, trashed)
	}
	if res := olive.Post("/admin/memos/2/actions/force_delete", nil); res.Status != http.StatusSeeOther {
		t.Fatalf("force delete = %d %s", res.Status, res.Body)
	}
	if exists, _ := state(2); exists {
		t.Fatal("force delete kept the row")
	}
	for _, ev := range []string{"admin.memo.delete", "admin.memo.restore", "admin.memo.force_delete"} {
		if !memoEvent(rec.Events(), ev, audit.Success) {
			t.Errorf("%s was not audited", ev)
		}
	}
	if !memoEvent(rec.Events(), "admin.memo.restore", audit.Denied) {
		t.Error("the clerk's refused restore was not audited")
	}
}

func memoEvent(evs []audit.Event, action string, o audit.Outcome) bool {
	for _, e := range evs {
		if e.Action == action && e.Outcome == o {
			return true
		}
	}
	return false
}
