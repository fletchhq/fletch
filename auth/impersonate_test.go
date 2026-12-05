package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

type eventLog struct {
	mu     sync.Mutex
	events []auth.ImpersonationEvent
	fail   error
}

func (l *eventLog) record(_ context.Context, e auth.ImpersonationEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fail != nil {
		return l.fail
	}
	l.events = append(l.events, e)
	return nil
}

func (l *eventLog) last() auth.ImpersonationEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.events) == 0 {
		return auth.ImpersonationEvent{}
	}
	return l.events[len(l.events)-1]
}

var errNotStaff = errors.New("not staff")

func onlyStaff(_ context.Context, actor, _ string) error {
	if actor != "admin" {
		return errNotStaff
	}
	return nil
}

type impFixture struct {
	c     *auth.SessionCookie
	store auth.SessionStore
	im    *auth.Impersonation
	log   *eventLog
	rev   *revocations
}

func newImpFixture(t *testing.T) *impFixture {
	t.Helper()
	f := &impFixture{store: auth.MemorySessions(), log: &eventLog{}, rev: &revocations{}}
	var err error
	f.c, err = auth.NewSessionCookie(f.store, secret, auth.WithOnSessionRevoked(f.rev.add))
	if err != nil {
		t.Fatal(err)
	}
	f.im, err = auth.NewImpersonation(f.c, onlyStaff, f.log.record)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// withCookie returns a request carrying the session cookie set on rec, or
// on prev when rec set none.
func withCookie(rec *httptest.ResponseRecorder, prev *http.Request) *http.Request {
	r := httptest.NewRequest("POST", "/", nil)
	r.RemoteAddr = "192.0.2.10:5555"
	for _, ck := range rec.Result().Cookies() {
		r.AddCookie(ck)
		return r
	}
	for _, ck := range prev.Cookies() {
		r.AddCookie(ck)
	}
	return r
}

func (f *impFixture) login(t *testing.T, subject string) *http.Request {
	t.Helper()
	rec := httptest.NewRecorder()
	login := httptest.NewRequest("POST", "/login", nil)
	if err := f.c.LoginSession(rec, login, auth.Session{Subject: subject, Data: map[string]string{"tenant": "t1"}, AMR: []string{"pwd", "mfa"}}); err != nil {
		t.Fatal(err)
	}
	return withCookie(rec, login)
}

func (f *impFixture) session(t *testing.T, r *http.Request) auth.Session {
	t.Helper()
	s, err := f.c.AuthenticateSession(r)
	if err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	return s
}

func TestImpersonationStartStop(t *testing.T) {
	f := newImpFixture(t)
	r := f.login(t, "admin")
	before := f.session(t, r)

	rec := httptest.NewRecorder()
	if err := f.im.Start(rec, r, "cust-9", "ticket 42"); err != nil {
		t.Fatal(err)
	}
	ir := withCookie(rec, r)
	imp := f.session(t, ir)
	if imp.Subject != "cust-9" || imp.ImpersonatorID != "admin" || imp.ID == before.ID {
		t.Fatalf("impersonation session = %+v", imp)
	}
	if !imp.AuthTime.Equal(before.AuthTime) || !slices.Equal(imp.AMR, []string{"pwd", "mfa"}) || imp.Data != nil {
		t.Fatalf("impersonation kept the wrong login facts: %+v", imp)
	}
	if _, err := f.c.AuthenticateSession(r); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("the pre-impersonation cookie still works: %v", err)
	}
	if ev := f.log.last(); ev.Action != auth.ImpersonationStart || ev.Actor != "admin" || ev.Target != "cust-9" || ev.Reason != "ticket 42" || ev.IP != "192.0.2.10" {
		t.Fatalf("start event = %+v", ev)
	}

	var ctxUser, ctxImp string
	var impersonating bool
	auth.SessionMiddleware(f.c)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctxUser, _ = auth.User(r.Context())
		ctxImp, _ = auth.Impersonator(r.Context())
		impersonating = auth.IsImpersonating(r.Context())
	})).ServeHTTP(httptest.NewRecorder(), ir)
	if ctxUser != "cust-9" || ctxImp != "admin" || !impersonating {
		t.Fatalf("context user %q impersonator %q (%v)", ctxUser, ctxImp, impersonating)
	}

	rec = httptest.NewRecorder()
	if err := f.im.Stop(rec, ir); err != nil {
		t.Fatal(err)
	}
	back := withCookie(rec, ir)
	restored := f.session(t, back)
	if restored.Subject != "admin" || restored.ImpersonatorID != "" || restored.Data["tenant"] != "t1" ||
		!restored.AuthTime.Equal(before.AuthTime) || !restored.CreatedAt.Equal(before.CreatedAt) {
		t.Fatalf("restored = %+v, before = %+v", restored, before)
	}
	if restored.ID == before.ID || restored.ID == imp.ID || restored.ID == imp.ImpersonatorSessionID {
		t.Fatal("Stop reused a session id")
	}
	if _, err := f.c.AuthenticateSession(ir); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("impersonation cookie works after Stop: %v", err)
	}
	if list, _ := f.store.(auth.UserSessionStore).ListByUser(context.Background(), "admin"); len(list) != 1 {
		t.Fatalf("admin sessions after Stop = %d, want 1 (parked session left behind?)", len(list))
	}
	if ev := f.log.last(); ev.Action != auth.ImpersonationStop || ev.Actor != "admin" || ev.Target != "cust-9" {
		t.Fatalf("stop event = %+v", ev)
	}
	if got := f.rev.list(); !slices.Contains(got, before.ID) || !slices.Contains(got, imp.ID) || !slices.Contains(got, imp.ImpersonatorSessionID) {
		t.Fatalf("revoked %v: every replaced session must be reported for Live eviction", got)
	}
}

func TestImpersonationRefusals(t *testing.T) {
	f := newImpFixture(t)

	user := f.login(t, "mallory")
	if err := f.im.Start(httptest.NewRecorder(), user, "cust-9", ""); !errors.Is(err, errNotStaff) {
		t.Fatalf("unauthorized actor: %v", err)
	}
	if ev := f.log.last(); ev.Action != auth.ImpersonationDenied || ev.Actor != "mallory" || ev.Target != "cust-9" || !errors.Is(ev.Err, errNotStaff) {
		t.Fatalf("denial event = %+v", ev)
	}
	if s := f.session(t, user); s.Subject != "mallory" || s.ImpersonatorID != "" {
		t.Fatalf("a refused start changed the session: %+v", s)
	}

	admin := f.login(t, "admin")
	if err := f.im.Start(httptest.NewRecorder(), admin, "admin", ""); !errors.Is(err, auth.ErrSelfImpersonation) {
		t.Fatalf("self: %v", err)
	}
	if ev := f.log.last(); ev.Action != auth.ImpersonationDenied || !errors.Is(ev.Err, auth.ErrSelfImpersonation) {
		t.Fatalf("self denial event = %+v", ev)
	}
	if err := f.im.Stop(httptest.NewRecorder(), admin); !errors.Is(err, auth.ErrNotImpersonating) {
		t.Fatalf("Stop while not impersonating: %v", err)
	}
	if f.session(t, admin).Subject != "admin" {
		t.Fatal("refused Stop changed the session")
	}

	rec := httptest.NewRecorder()
	if err := f.im.Start(rec, admin, "staff-2", ""); err != nil {
		t.Fatal(err)
	}
	ir := withCookie(rec, admin)
	if err := f.im.Start(httptest.NewRecorder(), ir, "cust-9", ""); !errors.Is(err, auth.ErrAlreadyImpersonating) {
		t.Fatalf("nested: %v", err)
	}
	if ev := f.log.last(); ev.Action != auth.ImpersonationDenied || ev.Actor != "admin" || !errors.Is(ev.Err, auth.ErrAlreadyImpersonating) {
		t.Fatalf("nested denial event = %+v", ev)
	}
	if s := f.session(t, ir); s.Subject != "staff-2" || s.ImpersonatorID != "admin" {
		t.Fatalf("nested attempt changed the session: %+v", s)
	}

	if err := f.im.Start(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil), "cust-9", ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("no session: %v", err)
	}
}

func TestImpersonationAuditFailureUndoesStart(t *testing.T) {
	f := newImpFixture(t)
	r := f.login(t, "admin")
	before := f.session(t, r)
	f.log.fail = errors.New("audit down")
	rec := httptest.NewRecorder()
	if err := f.im.Start(rec, r, "cust-9", ""); err == nil {
		t.Fatal("start without an audit record succeeded")
	}
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("cookie set for an unaudited impersonation")
	}
	if s := f.session(t, r); s.ID != before.ID || s.Subject != "admin" {
		t.Fatalf("session after failed start = %+v", s)
	}
	if list, _ := f.store.(auth.UserSessionStore).ListByUser(context.Background(), "cust-9"); len(list) != 0 {
		t.Fatalf("impersonation session left behind: %+v", list)
	}
	if list, _ := f.store.(auth.UserSessionStore).ListByUser(context.Background(), "admin"); len(list) != 1 {
		t.Fatalf("admin sessions = %d, want 1", len(list))
	}
}

func TestRevokingImpersonatorEndsImpersonation(t *testing.T) {
	f := newImpFixture(t)
	r := f.login(t, "admin")
	rec := httptest.NewRecorder()
	if err := f.im.Start(rec, r, "cust-9", ""); err != nil {
		t.Fatal(err)
	}
	ir := withCookie(rec, r)
	if err := f.c.RevokeUser(context.Background(), "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.c.AuthenticateSession(ir); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("impersonation outlived its revoked impersonator: %v", err)
	}
	if list, _ := f.store.(auth.UserSessionStore).ListByUser(context.Background(), "cust-9"); len(list) != 0 {
		t.Fatalf("orphaned impersonation session kept: %+v", list)
	}
}

func TestLogoutDuringImpersonationEndsBoth(t *testing.T) {
	f := newImpFixture(t)
	r := f.login(t, "admin")
	rec := httptest.NewRecorder()
	if err := f.im.Start(rec, r, "cust-9", ""); err != nil {
		t.Fatal(err)
	}
	ir := withCookie(rec, r)
	if err := f.c.Logout(httptest.NewRecorder(), ir); err != nil {
		t.Fatal(err)
	}
	for _, u := range []string{"admin", "cust-9"} {
		if list, _ := f.store.(auth.UserSessionStore).ListByUser(context.Background(), u); len(list) != 0 {
			t.Fatalf("%s sessions after logout: %+v", u, list)
		}
	}
}

func TestImpersonationSlidesParkedSession(t *testing.T) {
	clk := &testClock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	store := auth.MemorySessions(auth.WithClock(clk.now))
	c, err := auth.NewSessionCookie(store, secret, auth.WithCookieClock(clk.now), auth.WithIdleTimeout(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	im, err := auth.NewImpersonation(c, onlyStaff, (&eventLog{}).record)
	if err != nil {
		t.Fatal(err)
	}
	r := loginReq(t, c, "admin")
	rec := httptest.NewRecorder()
	if err := im.Start(rec, r, "cust-9", ""); err != nil {
		t.Fatal(err)
	}
	ir := withCookie(rec, r)
	for range 6 {
		clk.add(4 * time.Minute)
		if _, err := c.AuthenticateSession(ir); err != nil {
			t.Fatalf("active impersonation idled out with its parked session: %v", err)
		}
	}
}

func TestNewImpersonationRequiresHooks(t *testing.T) {
	c, _ := newCookie(t)
	if _, err := auth.NewImpersonation(c, nil, (&eventLog{}).record); err == nil {
		t.Fatal("nil authorize accepted")
	}
	if _, err := auth.NewImpersonation(c, onlyStaff, nil); err == nil {
		t.Fatal("nil record accepted")
	}
	if _, err := auth.NewImpersonation(nil, onlyStaff, (&eventLog{}).record); err == nil {
		t.Fatal("nil cookie accepted")
	}
}
