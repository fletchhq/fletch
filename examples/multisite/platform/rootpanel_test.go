package platform_test

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/auth/rbac"
)

type thing struct {
	ID   string
	Name string
}

type thingRepo struct {
	mu   sync.Mutex
	rows map[string]thing
	next int
}

func (r *thingRepo) List(_ context.Context, q admin.ListQuery) (admin.Page[thing], error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []thing
	for _, id := range []string{"t1", "t2", "t3"} {
		if t, ok := r.rows[id]; ok {
			out = append(out, t)
		}
	}
	return admin.NewPage(out, q, int64(len(out))), nil
}

func (r *thingRepo) Find(_ context.Context, id string) (thing, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.rows[id]
	if !ok {
		return thing{}, admin.ErrNotFound
	}
	return t, nil
}

func (r *thingRepo) Create(_ context.Context, ch admin.Changes) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	name, _, _ := admin.Change[string](ch, "name")
	r.next++
	id := "t" + string(rune('0'+r.next))
	r.rows[id] = thing{ID: id, Name: name}
	return id, nil
}

func (r *thingRepo) Update(_ context.Context, id string, ch admin.Changes) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	t, ok := r.rows[id]
	if !ok {
		return admin.ErrNotFound
	}
	if v, set, _ := admin.Change[string](ch, "name"); set {
		t.Name = v
	}
	r.rows[id] = t
	return nil
}

func (r *thingRepo) Delete(_ context.Context, id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.rows[id]; !ok {
		return admin.ErrNotFound
	}
	delete(r.rows, id)
	return nil
}

const rootAdminHost = "ops.platform.test"

// onHost serves h as if every request came for host, so an httptest
// server reaches a Host group.
func onHost(host string, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = host
		h.ServeHTTP(w, r)
	})
}

var pageURLs = regexp.MustCompile(`(href|src|action)="([^"]*)"`)

func TestRootPanelOnItsOwnHost(t *testing.T) {
	repo := &thingRepo{rows: map[string]thing{"t1": {ID: "t1", Name: "First"}}, next: 1}
	pol, err := rbac.NewPolicy(rbac.Role{Name: "staff", Permissions: []rbac.Permission{"*"}})
	if err != nil {
		t.Fatal(err)
	}
	panel := admin.New("ops", admin.WithPath("/"), admin.WithPolicy(pol),
		admin.WithSubject(admintest.Subjects(map[string]rbac.Subject{"ann": {Roles: []string{"staff"}}})))
	err = panel.Register(admin.NewResource("things", repo).
		Key(func(t *thing) string { return t.ID }).
		Title(func(t *thing) string { return t.Name }).
		Fields(admin.Text("name", admin.Get(func(t *thing) string { return t.Name })).Required()).
		Actions(admin.Action[thing, string, struct{}]("ping", "Ping").
			Run(func(context.Context, []*thing, struct{}, admin.RunInfo) (admin.Result, error) {
				return admin.Toast("pong"), nil
			})))
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte("test-csrf-secret-0123456789abcdefgh"))
	if err != nil {
		t.Fatal(err)
	}
	app := fletch.New(fletch.WithAuth(admintest.Auth()))
	app.Use(csrf)
	if err := fletch.MountAdmin(app, admin.New("other", admin.WithPath("/"), admin.WithPolicy(pol), admin.WithSubject(admintest.Subjects(nil)))); err == nil ||
		!strings.Contains(err.Error(), "a panel at / would cover the app's routes") {
		t.Fatalf("MountAdmin with WithPath(\"/\"): %v", err)
	}
	if err := fletch.MountAdminHost(app, rootAdminHost, panel); err != nil {
		t.Fatal(err)
	}
	ann := admintest.New(t, onHost(rootAdminHost, app.Handler())).As("ann")

	home := ann.Get("/")
	if home.Status != http.StatusOK {
		t.Fatalf("GET / = %d %s", home.Status, home.Body)
	}
	for _, want := range []string{`href="/"`, `href="/things"`} {
		if !strings.Contains(home.Body, want) {
			t.Errorf("GET / lacks %s", want)
		}
	}
	for _, path := range []string{"/", "/things", "/things/t1", "/things/t1/edit", "/things/new"} {
		res := ann.Get(path)
		if res.Status != http.StatusOK {
			t.Fatalf("GET %s = %d", path, res.Status)
		}
		for _, m := range pageURLs.FindAllStringSubmatch(res.Body, -1) {
			if strings.Contains(m[2], "//") {
				t.Errorf("GET %s links %q", path, m[2])
			}
			if m[1] != "action" && strings.HasPrefix(m[2], "/") {
				if r := ann.Get(m[2]); r.Status >= 400 {
					t.Errorf("GET %s: its link %s = %d", path, m[2], r.Status)
				}
			}
		}
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		if res := ann.Get(path); res.Status != http.StatusOK || strings.Contains(res.Body, "<html") {
			t.Errorf("GET %s on the admin host = %d, want the app's probe", path, res.Status)
		}
	}
	if res := ann.Get("/elsewhere"); res.Status != http.StatusNotFound {
		t.Errorf("GET /elsewhere = %d, want the app's 404", res.Status)
	}

	f := ann.Live("/things/t1/edit").Push("form.save", map[string]any{"name": "Renamed"})
	if f.Redirect != "/things/t1?n=updated" || repo.rows["t1"].Name != "Renamed" {
		t.Fatalf("edit: %+v %+v", f, repo.rows["t1"])
	}
	f = ann.Live("/things/new").Push("form.save", map[string]any{"name": "Second"})
	if f.Redirect != "/things/t2?n=created" {
		t.Fatalf("create: %+v", f)
	}
	res := ann.Post("/things/t1/actions/ping", nil)
	if loc := res.Header.Get("Location"); res.Status != http.StatusSeeOther || !strings.HasPrefix(loc, "/things/t1?flash=") {
		t.Fatalf("action = %d %q", res.Status, loc)
	}
	if res := ann.PostRaw("/things/t2/delete", nil); res.Status != http.StatusForbidden {
		t.Errorf("delete without a CSRF token = %d", res.Status)
	}
	res = ann.Post("/things/t2/delete", nil)
	if loc := res.Header.Get("Location"); res.Status != http.StatusSeeOther || loc != "/things?n=deleted" {
		t.Fatalf("delete = %d %q", res.Status, loc)
	}
	if _, ok := repo.rows["t2"]; ok {
		t.Error("delete kept the row")
	}
}
