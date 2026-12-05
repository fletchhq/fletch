package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
)

var textareaRE = regexp.MustCompile(`(?s)<textarea[^>]*name="notes"[^>]*>(.*?)</textarea>`)

func TestTextareaValueHasNoLiveMarkers(t *testing.T) {
	w := newWorld(t)
	w.store.mu.Lock()
	wd := w.store.widgets[1]
	wd.Notes = "line one\nline <two>"
	w.store.widgets[1] = wd
	w.store.mu.Unlock()
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	m := textareaRE.FindStringSubmatch(l.HTML)
	if m == nil {
		t.Fatalf("no notes textarea:\n%.2000s", l.HTML)
	}
	if m[1] != "\nline one\nline &lt;two&gt;" {
		t.Fatalf("textarea content = %q", m[1])
	}
	f := l.Push("form.save", map[string]any{"name": "Anchor 2"})
	if f.Err != nil {
		t.Fatalf("save: %+v", f)
	}
	if got := w.widget(1); got.Name != "Anchor 2" || got.Notes != "line one\nline <two>" {
		t.Fatalf("saving another field changed notes: %+v", got)
	}
}

func TestLiveOptionsCannotReplaceThePanelGuards(t *testing.T) {
	allowAll := func(context.Context, *live.Session, live.Event) error { return nil }
	w := newWorld(t, admin.WithLiveOptions(
		live.WithEventAuthorizer(allowAll),
		live.WithTransport(live.TransportWebSocket),
		live.WithSessionBinding(func(*http.Request) string { return "" }),
	))
	l := w.c.As("otto").Live("/admin/widgets/1/edit")
	subjects["otto"] = rbac.Subject{Roles: []string{"viewer"}}
	t.Cleanup(func() { subjects["otto"] = rbac.Subject{Roles: []string{"ops"}} })
	f := l.Push("form.save", map[string]any{"name": "Hijack"})
	if f.Err["code"] != "W0403" {
		t.Fatalf("a caller's authorizer replaced the panel's: %+v", f)
	}
	if w.widget(1).Name != "Anchor" {
		t.Fatal("rejected event wrote the row")
	}
}

func TestEveryFormEventRechecksTheRow(t *testing.T) {
	pol, _ := rbac.NewPolicy(roles...)
	pol.RegisterResource("widget", func(_ context.Context, _ rbac.Subject, perm rbac.Permission, res any) error {
		if wd, ok := res.(*widget); ok && wd.Kind == "locked" && perm == "widget:update" {
			return rbac.ErrForbidden
		}
		return nil
	})
	for _, ev := range []struct {
		name    string
		payload any
	}{
		{"form.change", map[string]any{"name": "Changed"}},
		{"form.preview", map[string]any{"field": "notes", "text": "x"}},
		{"form.save", map[string]any{"name": "Changed"}},
	} {
		t.Run(ev.name, func(t *testing.T) {
			w := newWorld(t, admin.WithPolicy(pol))
			l := w.c.As("otto").Live("/admin/widgets/1/edit")
			w.store.mu.Lock()
			wd := w.store.widgets[1]
			wd.Kind = "locked"
			w.store.widgets[1] = wd
			w.store.mu.Unlock()
			f := l.Push(ev.name, ev.payload)
			if f.Err == nil {
				t.Fatalf("%s on a row the policy now forbids was accepted: %+v", ev.name, f)
			}
			if w.widget(1).Name != "Anchor" {
				t.Fatal("forbidden event wrote the row")
			}
			found := false
			for _, e := range w.rec.Events() {
				if e.Action == "admin.widget.update" && e.Outcome == audit.Denied && e.Metadata["event"] == ev.name {
					found = true
				}
			}
			if !found {
				t.Errorf("denied %s was not audited: %+v", ev.name, w.rec.Events())
			}
		})
	}
}

func TestLiveWritesNeedTheCSRFToken(t *testing.T) {
	w := newWorld(t)
	otto := w.c.As("otto")
	l := otto.Live("/admin/widgets/1/edit")

	hdr := http.Header{admintest.UserHeader: {"otto"}}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if c, res, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(w.c.URL(), "http")+"/admin/widgets/1/edit", &websocket.DialOptions{HTTPHeader: hdr}); err == nil {
		_ = c.CloseNow()
		t.Fatal("the panel accepted a WebSocket, whose writes carry no CSRF token")
	} else if res == nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("WebSocket dial: %v %v", res, err)
	}

	body, _ := json.Marshal(map[string]any{"t": "push", "ref": 1, "n": "form.save", "p": map[string]any{"name": "Forged"}})
	for _, tok := range []string{"", "forged"} {
		req, _ := http.NewRequest(http.MethodPost, w.c.URL()+"/admin/widgets/1/edit", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(admintest.UserHeader, "otto")
		if tok != "" {
			req.Header.Set("X-CSRF-Token", tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("event POST with token %q = %d, want 403", tok, res.StatusCode)
		}
	}
	if w.widget(1).Name != "Anchor" {
		t.Fatal("event without a valid CSRF token wrote the row")
	}
	if f := l.Push("form.save", map[string]any{"name": "Real"}); f.Err != nil || w.widget(1).Name != "Real" {
		t.Fatalf("event with the page's token: %+v", f)
	}
}

func TestLogoutEvictsAdminLiveSessions(t *testing.T) {
	w := newWorld(t, admin.WithAuth(bindingAuth{admintest.Auth()}))
	w.c.As("otto").Live("/admin/widgets/1/edit")
	n := 0
	for _, h := range w.panel.LiveHandlers() {
		n += h.EvictBinding("session-otto")
	}
	if n != 1 {
		t.Fatalf("EvictBinding(session-otto) ended %d sessions, want 1: the panel does not bind to the auth session", n)
	}
}

type bindingAuth struct{ auth.Authenticator }

func (bindingAuth) BindingKey(r *http.Request) string {
	if u := r.Header.Get(admintest.UserHeader); u != "" {
		return "session-" + u
	}
	return ""
}

func TestDeniedAccessIsAudited(t *testing.T) {
	w := newWorld(t)
	w.c.As("oscar").Get("/admin/orders")
	w.c.As("vera").Get("/admin/widgets/1/edit")
	for _, action := range []string{"admin.access", "admin.widget.edit"} {
		if !hasEvent(w.rec.Events(), action, audit.Denied) {
			t.Errorf("denied %s was not audited: %+v", action, w.rec.Events())
		}
	}

	pol, _ := rbac.NewPolicy(roles...)
	pol.RegisterResource("widget", func(_ context.Context, _ rbac.Subject, perm rbac.Permission, _ any) error {
		if perm == "widget:view" || perm == "widget:update" {
			return rbac.ErrForbidden
		}
		return nil
	})
	w = newWorld(t, admin.WithPolicy(pol))
	w.c.As("otto").Get("/admin/widgets/1")
	w.c.As("otto").Get("/admin/widgets/1/edit")
	for _, action := range []string{"admin.widget.view", "admin.widget.update"} {
		if !hasEvent(w.rec.Events(), action, audit.Denied) {
			t.Errorf("row-denied %s was not audited: %+v", action, w.rec.Events())
		}
	}
}

func TestTwoStandalonePanelsShareOneMux(t *testing.T) {
	pol, _ := rbac.NewPolicy(append(roles, rbac.Role{Name: "partner", Permissions: []rbac.Permission{"partners:access", "order:list", "order:view"}})...)
	subj := admin.WithSubject(admintest.Subjects(map[string]rbac.Subject{"ada": {Roles: []string{"admin"}}}))
	mk := func(id string) *admin.Panel {
		p := admin.New(id, admin.WithAuth(admintest.Auth()), subj, admin.WithPolicy(pol), admin.WithCSRFSecret([]byte(csrfSecret)))
		if err := p.Register(orderResource(&orderRepo{rows: []order{{ID: "ord_1", Number: "1", Partner: "north"}}}, new([]string))); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mux := http.NewServeMux()
	if err := admin.Mount(mux, mk("admin"), mk("partners")); err != nil {
		t.Fatal(err)
	}
	c := admintest.New(t, mux).As("ada")
	for _, path := range []string{"/admin/orders", "/partners/orders"} {
		if res := c.Get(path); res.Status != http.StatusOK || !strings.Contains(res.Body, "data-f-live") {
			t.Fatalf("GET %s = %d", path, res.Status)
		}
		c.Live(path).Push("index.sort", map[string]any{"key": "total"})
	}
	if res := c.Get(client.Path()); res.Status != http.StatusOK {
		t.Errorf("Live runtime = %d", res.Status)
	}
	if err := admin.Mount(http.NewServeMux(), mk("admin"), admin.New("admin")); err == nil || !strings.Contains(err.Error(), "two panels at /admin") {
		t.Fatalf("Mount with two panels on one path: %v", err)
	}
}
