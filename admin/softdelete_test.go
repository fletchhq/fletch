package admin_test

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

type note struct {
	ID      int64
	Title   string
	Trashed bool
}

// noteRepo is a SoftDeletable repository in memory. Live rows and trashed
// rows are kept apart the way a NockRepo with SoftDelete keeps them.
type noteRepo struct {
	mu   sync.Mutex
	rows map[int64]*note
}

func (r *noteRepo) in(scope nock.TrashScope, n *note) bool {
	switch scope {
	case nock.WithTrashed:
		return true
	case nock.OnlyTrashed:
		return n.Trashed
	}
	return !n.Trashed
}

func (r *noteRepo) List(_ context.Context, q admin.ListQuery) (admin.Page[note], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []note
	for _, n := range r.rows {
		if r.in(q.Trash, n) && (q.Search == "" || strings.Contains(strings.ToLower(n.Title), strings.ToLower(q.Search))) {
			out = append(out, *n)
		}
	}
	slices.SortFunc(out, func(a, b note) int { return int(a.ID - b.ID) })
	lo := min(q.Offset(), len(out))
	hi := min(lo+q.PerPage, len(out))
	return admin.NewPage(out[lo:hi], q, int64(len(out))), nil
}

func (r *noteRepo) find(id int64, scope nock.TrashScope) (note, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.rows[id]
	if !ok || !r.in(scope, n) {
		return note{}, admin.ErrNotFound
	}
	return *n, nil
}

func (r *noteRepo) Find(_ context.Context, id int64) (note, error) {
	return r.find(id, nock.ActiveOnly)
}

func (r *noteRepo) FindTrashed(_ context.Context, id int64) (note, error) {
	return r.find(id, nock.OnlyTrashed)
}

func (r *noteRepo) Trashed(_ context.Context, ids []int64) (map[int64]bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[int64]bool{}
	for _, id := range ids {
		if n, ok := r.rows[id]; ok && n.Trashed {
			out[id] = true
		}
	}
	return out, nil
}

func (r *noteRepo) set(id int64, from nock.TrashScope, trashed bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.rows[id]
	if !ok || !r.in(from, n) {
		return admin.ErrNotFound
	}
	n.Trashed = trashed
	return nil
}

func (r *noteRepo) Create(_ context.Context, ch admin.Changes) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	title, _, _ := admin.Change[string](ch, "title")
	id := int64(len(r.rows) + 1)
	r.rows[id] = &note{ID: id, Title: title}
	return id, nil
}

func (r *noteRepo) Update(_ context.Context, id int64, ch admin.Changes) error {
	title, _, _ := admin.Change[string](ch, "title")
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.rows[id]
	if !ok || n.Trashed {
		return admin.ErrNotFound
	}
	n.Title = title
	return nil
}

func (r *noteRepo) Delete(_ context.Context, id int64) error {
	return r.set(id, nock.ActiveOnly, true)
}

func (r *noteRepo) Restore(_ context.Context, id int64) error {
	return r.set(id, nock.OnlyTrashed, false)
}

func (r *noteRepo) ForceDelete(_ context.Context, id int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[id]; !ok {
		return admin.ErrNotFound
	}
	delete(r.rows, id)
	return nil
}

func (r *noteRepo) state(id int64) (exists, trashed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	n, ok := r.rows[id]
	return ok, ok && n.Trashed
}

const trashedTitle = "Zebra ledger"

// notesWorld is a panel with one soft-deletable resource of kind widget:
// ada may do anything, otto may delete but not restore or force delete,
// and vera may only list and view. Note 2 is in the trash.
func notesWorld(t *testing.T) (*world, *noteRepo) {
	t.Helper()
	repo := &noteRepo{rows: map[int64]*note{
		1: {ID: 1, Title: "Alpha memo"},
		2: {ID: 2, Title: trashedTitle, Trashed: true},
		3: {ID: 3, Title: "Gamma memo"},
	}}
	w := newWorldWith(t, func(*orderRepo, *store) []admin.Registrable {
		return []admin.Registrable{admin.NewResource("notes", repo, admin.Kind("widget"), admin.WithSoftDeletes(), admin.GlobalSearch(5)).
			Key(func(n *note) int64 { return n.ID }).
			Title(func(n *note) string { return n.Title }).
			Fields(admin.Text("title", admin.Get(func(n *note) string { return n.Title })).Searchable().Sortable()).
			Actions(admin.Action[note, int64, struct{}]("pin", "Pin").Both().
				Run(func(context.Context, []*note, struct{}, admin.RunInfo) (admin.Result, error) {
					return admin.Toast("pinned"), nil
				}))}
	})
	return w, repo
}

func TestSoftDeletedRowsNeverLeakByDefault(t *testing.T) {
	w, _ := notesWorld(t)
	ada := w.c.As("ada")
	for _, path := range []string{"/admin/notes", "/admin/notes?q=zeb", "/admin/notes?f.trashed=bogus", "/admin/notes?f.trashed=1", "/admin/notes?f.trashed=WITH", "/admin/notes?trashed=1", "/admin/notes/export.csv", "/admin/notes/export.csv?q=zeb", "/admin/notes/1"} {
		res := ada.Get(path)
		wantStatus(t, res.Status, http.StatusOK, res.Body)
		if strings.Contains(res.Body, trashedTitle) {
			t.Errorf("GET %s leaks the trashed row", path)
		}
	}
	if body := ada.Get("/admin/notes").Body; !strings.Contains(body, "Alpha memo") || !strings.Contains(body, "Gamma memo") {
		t.Error("the default index lost live rows")
	}
	for _, path := range []string{"/admin/notes/2", "/admin/notes/2/edit"} {
		if res := ada.Get(path); res.Status != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404 for a trashed row", path, res.Status)
		}
	}
	if f := ada.Live("/admin/_search").Push("palette.search", map[string]any{"q": "zeb"}); strings.Contains(f.Raw, trashedTitle) {
		t.Error("the command palette leaks the trashed row")
	}
	if f := ada.Live("/admin/notes").Push("index.search", map[string]any{"q": "zeb"}); strings.Contains(f.Raw, trashedTitle) {
		t.Error("Live search leaks the trashed row")
	}
	if body := ada.Get("/admin/notes").Body; strings.Contains(body, "Force delete") || strings.Contains(body, ">Restore<") {
		t.Error("the default index offers trash actions")
	}
}

var rowHref = regexp.MustCompile(`/admin/notes/2[^"]*`)

func TestTrashedFilterScopesAreExplicit(t *testing.T) {
	w, _ := notesWorld(t)
	ada := w.c.As("ada")

	only := ada.Get("/admin/notes?f.trashed=only")
	wantStatus(t, only.Status, http.StatusOK, only.Body)
	if !strings.Contains(only.Body, trashedTitle) || strings.Contains(only.Body, "Alpha memo") {
		t.Fatal("Only trashed does not show just the trash")
	}
	if got := rowHref.FindString(only.Body); got != "/admin/notes/2?trashed=1" {
		t.Errorf("trashed row links %q", got)
	}
	if !strings.Contains(only.Body, "Force delete") || strings.Contains(only.Body, ">Pin<") {
		t.Error("Only trashed should offer the trash actions and not the live ones")
	}
	with := ada.Get("/admin/notes?f.trashed=with").Body
	for _, want := range []string{trashedTitle, "Alpha memo", "Gamma memo", "Force delete"} {
		if !strings.Contains(with, want) {
			t.Errorf("With trashed lacks %q", want)
		}
	}
	if !strings.Contains(ada.Get("/admin/notes/export.csv?f.trashed=only").Body, trashedTitle) {
		t.Error("an export that asks for the trash does not get it")
	}

	d := ada.Get("/admin/notes/2?trashed=1")
	wantStatus(t, d.Status, http.StatusOK, d.Body)
	if !strings.Contains(d.Body, trashedTitle) || !strings.Contains(d.Body, "In the trash") {
		t.Error("the trashed detail does not say it is in the trash")
	}
	if strings.Contains(d.Body, "/admin/notes/2/edit") || strings.Contains(d.Body, "/admin/notes/2/delete") {
		t.Error("a trashed row offers edit or delete")
	}
	if live := ada.Get("/admin/notes/1?trashed=1").Body; strings.Contains(live, "In the trash") || !strings.Contains(live, "/admin/notes/1/edit") {
		t.Error("a live row shown with trashed=1 is marked as trashed")
	}
}

func TestDeleteOnSoftDeletableResourceMovesToTrash(t *testing.T) {
	w, repo := notesWorld(t)
	res := w.c.As("otto").Post("/admin/notes/1/delete", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if loc := res.Header.Get("Location"); loc != "/admin/notes?n=trashed" {
		t.Errorf("delete redirect = %q", loc)
	}
	if exists, trashed := repo.state(1); !exists || !trashed {
		t.Fatalf("delete: exists=%v trashed=%v, want a trashed row", exists, trashed)
	}
	if body := w.c.As("otto").Get("/admin/notes?n=trashed").Body; !strings.Contains(body, "moved to the trash") || strings.Contains(body, "Alpha memo") {
		t.Error("after delete the row is still listed or the notice is missing")
	}
	if res := w.c.As("otto").Post("/admin/notes/2/delete", nil); res.Status != http.StatusNotFound {
		t.Errorf("deleting a trashed row = %d, want 404", res.Status)
	}
}

func TestRestoreAndForceDeleteNeedTheirPermissions(t *testing.T) {
	w, repo := notesWorld(t)
	for _, user := range []string{"otto", "vera"} {
		c := w.c.As(user)
		if body := c.Get("/admin/notes?f.trashed=only").Body; strings.Contains(body, "Force delete") || strings.Contains(body, ">Restore<") {
			t.Errorf("%s is offered trash actions", user)
		}
		if body := c.Get("/admin/notes/2?trashed=1").Body; strings.Contains(body, "Force delete") || strings.Contains(body, ">Restore<") {
			t.Errorf("%s is offered trash actions on the detail", user)
		}
		for _, key := range []string{"restore", "force_delete"} {
			res := c.Post("/admin/notes/2/actions/"+key, nil)
			wantStatus(t, res.Status, http.StatusForbidden, res.Body)
		}
		l := c.Live("/admin/notes?f.trashed=only")
		l.Push("index.select", map[string]any{"id": "2", "on": true})
		for _, key := range []string{"restore", "force_delete"} {
			if f := l.Push("action.open", map[string]any{"key": key}); regexp.MustCompile(`\b[0-9a-f]{24}\b`).MatchString(f.Raw) {
				t.Errorf("%s opened the bulk %s dialog", user, key)
			}
		}
	}
	if exists, trashed := repo.state(2); !exists || !trashed {
		t.Fatalf("unauthorized calls changed the trashed row: exists=%v trashed=%v", exists, trashed)
	}
	for _, key := range []string{"restore", "force_delete"} {
		if !hasEvent(w.rec.Events(), "admin.widget."+key, audit.Denied) {
			t.Errorf("denied %s was not audited: %+v", key, w.rec.Events())
		}
	}
}

func TestRestoreAndForceDeleteWorkOnTrashedRowsOnly(t *testing.T) {
	w, repo := notesWorld(t)
	ada := w.c.As("ada")
	for _, key := range []string{"restore", "force_delete"} {
		if res := ada.Post("/admin/notes/1/actions/"+key, nil); res.Status != http.StatusNotFound {
			t.Errorf("%s on a live row = %d, want 404", key, res.Status)
		}
	}
	if res := ada.Post("/admin/notes/2/actions/pin", nil); res.Status != http.StatusNotFound {
		t.Errorf("a live-row action on a trashed row = %d, want 404", res.Status)
	}
	if exists, trashed := repo.state(1); !exists || trashed {
		t.Fatal("trash actions touched a live row")
	}

	res := ada.Post("/admin/notes/2/actions/restore", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if exists, trashed := repo.state(2); !exists || trashed {
		t.Fatal("restore did not take the row out of the trash")
	}
	if body := ada.Get(res.Header.Get("Location")).Body; !strings.Contains(body, "Restored 1") {
		t.Error("restore toast missing")
	}
	if !hasEvent(w.store.Events(), "admin.widget.restore", audit.Success) {
		t.Errorf("restore was not audited in the transaction: %+v", w.store.Events())
	}

	if err := repo.set(3, nock.ActiveOnly, true); err != nil {
		t.Fatal(err)
	}
	res = ada.Post("/admin/notes/3/actions/force_delete", nil)
	wantStatus(t, res.Status, http.StatusSeeOther, res.Body)
	if loc := res.Header.Get("Location"); loc != "/admin/notes?f.trashed=only&n=purged" {
		t.Errorf("force delete redirect = %q", loc)
	}
	if exists, _ := repo.state(3); exists {
		t.Fatal("force delete kept the row")
	}
	if !hasEvent(w.store.Events(), "admin.widget.force_delete", audit.Success) {
		t.Errorf("force delete was not audited in the transaction: %+v", w.store.Events())
	}
}

func TestBulkTrashActionsRefuseLiveRows(t *testing.T) {
	w, repo := notesWorld(t)
	if err := repo.set(3, nock.ActiveOnly, true); err != nil {
		t.Fatal(err)
	}
	l := w.c.As("ada").Live("/admin/notes?f.trashed=with")
	for _, id := range []string{"1", "2", "3"} {
		l.Push("index.select", map[string]any{"id": id, "on": true})
	}
	run := runOf(t, l.Push("action.open", map[string]any{"key": "restore"}))
	f := l.Push("action.run", map[string]any{"run": run})
	if !strings.Contains(f.Raw, "You cannot run this action on every selected record.") {
		t.Errorf("a bulk restore that includes a live row ran: %.400s", f.Raw)
	}
	if _, trashed := repo.state(2); !trashed {
		t.Fatal("a refused bulk restore restored a row")
	}

	l = w.c.As("ada").Live("/admin/notes?f.trashed=only")
	l.Push("index.selectAll", map[string]any{})
	run = runOf(t, l.Push("action.open", map[string]any{"key": "restore"}))
	l.Push("action.run", map[string]any{"run": run})
	if raw, ok := l.AwaitEvent("admin:toast", 5*time.Second); !ok || !strings.Contains(string(raw), "Restored 2 notes.") {
		t.Errorf("bulk restore toast = %s", raw)
	}
	for _, id := range []int64{1, 2, 3} {
		if exists, trashed := repo.state(id); !exists || trashed {
			t.Errorf("note %d after a bulk restore: exists=%v trashed=%v", id, exists, trashed)
		}
	}
}

func runOf(t *testing.T, f admintest.Frame) string {
	t.Helper()
	m := regexp.MustCompile(`\b[0-9a-f]{24}\b`).FindString(f.Raw)
	if m == "" {
		t.Fatalf("no action dialog: %s", f.Raw)
	}
	return m
}

func TestWithSoftDeletesRegistration(t *testing.T) {
	w, _ := notesWorld(t)
	perms := w.panel.Permissions()
	for _, p := range []string{"widget:restore", "widget:force_delete"} {
		if !slices.Contains(perms, rbac.Permission(p)) {
			t.Errorf("Permissions() lacks %s", p)
		}
	}
	type row struct{ ID int64 }
	key := func(r *row) int64 { return r.ID }
	title := func(*row) string { return "" }
	for name, c := range map[string]struct {
		res  admin.Registrable
		want string
	}{
		"not soft-deletable": {admin.NewResource("widgets", widgetRepo{&store{}}, admin.WithSoftDeletes()).
			Key(func(w *widget) int64 { return w.ID }).Title(func(w *widget) string { return w.Name }), "WithSoftDeletes needs a writable SoftDeletable repository"},
		"nock repo without SoftDelete": {admin.NewResource("rows", admin.NockRepo[row](nock.T("rows"), nock.NewCol[int64]("rows", "id")), admin.WithSoftDeletes()).
			Key(key).Title(title), "WithSoftDeletes needs a writable SoftDeletable repository"},
		"restore key taken": {admin.NewResource("notes", &noteRepo{}, admin.WithSoftDeletes()).Key(func(n *note) int64 { return n.ID }).Title(func(n *note) string { return n.Title }).
			Actions(admin.Action[note, int64, struct{}]("restore", "Mine").Run(func(context.Context, []*note, struct{}, admin.RunInfo) (admin.Result, error) { return nil, nil })), `action key "restore" is taken`},
		"trashed filter taken": {admin.NewResource("notes", &noteRepo{}, admin.WithSoftDeletes()).Key(func(n *note) int64 { return n.ID }).Title(func(n *note) string { return n.Title }).
			Filters(admin.FilterCustom("trashed", "Mine", admin.FilterInputText, nil)), `duplicate filter "trashed"`},
	} {
		err := admin.New("admin").Register(c.res)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
	}
	ok := admin.NewResource("rows", admin.NockRepo[row](nock.T("rows"), nock.NewCol[int64]("rows", "id"), admin.SoftDelete(nock.NewCol[time.Time]("rows", "deleted_at"))), admin.WithSoftDeletes()).
		Key(key).Title(title)
	if err := admin.New("admin").Register(ok); err != nil {
		t.Errorf("NockRepo with SoftDelete: %v", err)
	}
}
