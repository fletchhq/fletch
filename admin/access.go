package admin

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/live"
)

type subjectEntry struct {
	s   rbac.Subject
	exp time.Time
}

type subjectCache struct {
	mu  sync.Mutex
	ttl time.Duration
	m   map[string]subjectEntry
}

func (c *subjectCache) get(ctx context.Context, userID string, resolve func(context.Context, string) (rbac.Subject, error)) (rbac.Subject, error) {
	now := time.Now()
	c.mu.Lock()
	if e, ok := c.m[userID]; ok && now.Before(e.exp) {
		c.mu.Unlock()
		return e.s, nil
	}
	c.mu.Unlock()
	s, err := resolve(ctx, userID)
	if err != nil {
		return rbac.Subject{}, err
	}
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]subjectEntry{}
	}
	if len(c.m) > 10000 {
		for k, e := range c.m {
			if now.After(e.exp) {
				delete(c.m, k)
			}
		}
	}
	c.m[userID] = subjectEntry{s: s, exp: now.Add(c.ttl)}
	c.mu.Unlock()
	return s, nil
}

var errUnauthenticated = errors.New("admin: not signed in")

// caller is who sent a request: the user it acts as and, while an admin
// impersonates that user, the admin.
type caller struct{ user, impersonator string }

func (p *Panel) authenticate(r *http.Request) (caller, error) {
	if sa, ok := p.auth.(auth.SessionAuthenticator); ok {
		sess, err := sa.AuthenticateSession(r)
		return caller{sess.Subject, sess.ImpersonatorID}, err
	}
	user, err := p.auth.Authenticate(r)
	imp, _ := auth.Impersonator(r.Context())
	return caller{user, imp}, err
}

// identify authenticates r and resolves its subject.
func (p *Panel) identify(r *http.Request) (caller, rbac.Subject, error) {
	who, err := p.authenticate(r)
	if err != nil || who.user == "" {
		return caller{}, rbac.Subject{}, errUnauthenticated
	}
	s, err := p.subjects.get(r.Context(), who.user, p.subjectFn)
	if err != nil {
		return who, rbac.Subject{}, err
	}
	if s.ID == "" {
		s.ID = who.user
	}
	return who, s, nil
}

type userKey struct{}

func (p *Panel) withSubject(ctx context.Context, who caller, s rbac.Subject) context.Context {
	ctx = context.WithValue(ctx, panelKey, p)
	ctx = context.WithValue(ctx, userKey{}, who.user)
	ctx = rbac.WithSubject(ctx, s)
	if who.impersonator != "" {
		ctx = auth.WithImpersonator(ctx, who.impersonator)
	}
	return audit.WithActor(ctx, s.ID)
}

// can reports whether the subject in ctx has perm by role, with no row.
func (p *Panel) can(ctx context.Context, perm rbac.Permission) bool {
	s, ok := rbac.SubjectFrom(ctx)
	return ok && p.policy.Can(s.Roles, perm)
}

// require checks perm, and the row policy when row is not nil.
func (p *Panel) require(ctx context.Context, perm rbac.Permission, row any) error {
	s, ok := rbac.SubjectFrom(ctx)
	if !ok {
		return rbac.ErrUnauthenticated
	}
	if row == nil {
		if !p.policy.Can(s.Roles, perm) {
			return rbac.ErrForbidden
		}
		return nil
	}
	return p.policy.Authorize(ctx, s, perm, row)
}

// Require checks perm for the subject of a panel request, for custom code
// such as action inputs.
func Require(ctx context.Context, perm rbac.Permission) error {
	ctx = adminContext(ctx)
	p := panelFrom(ctx)
	if p == nil {
		return rbac.ErrUnauthenticated
	}
	return p.require(ctx, perm, nil)
}

// Actor returns the ID of the subject acting in ctx.
func Actor(ctx context.Context) string {
	s, _ := rbac.SubjectFrom(adminContext(ctx))
	return s.ID
}

func isLiveTransport(r *http.Request) bool {
	return r.Header.Get("Upgrade") != "" || r.Header.Get("Accept") == "text/event-stream" || r.Method != http.MethodGet && r.Method != http.MethodHead
}

func safeMethod(m string) bool {
	return m == http.MethodGet || m == http.MethodHead || m == http.MethodOptions
}

// csrfOK compares the request's token, from X-CSRF-Token or the _csrf form
// field, with the one the CSRF middleware issued. No issued token fails.
func (p *Panel) csrfOK(r *http.Request) bool {
	want := p.csrfToken(r)
	if want == "" {
		return false
	}
	got := r.Header.Get(auth.DefaultCSRFHeader)
	if got == "" {
		r.Body = http.MaxBytesReader(nil, r.Body, 1<<20)
		if err := r.ParseForm(); err != nil {
			return false
		}
		got = r.PostForm.Get(auth.DefaultCSRFField)
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// gate authenticates the request and checks the panel permission,
// and returns the request with the subject in its context. It answers the
// request itself when it fails.
func (p *Panel) gate(w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	who, s, err := p.identify(r)
	if errors.Is(err, errUnauthenticated) {
		if p.loginURL != "" && !isLiveTransport(r) {
			http.Redirect(w, r, p.loginURL+"?next="+urlQueryEscape(r.URL.RequestURI()), http.StatusFound)
			return nil, false
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	if err != nil {
		slog.ErrorContext(r.Context(), "admin: resolving subject failed", "panel", p.id, "err", err)
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, false
	}
	r = r.WithContext(p.withSubject(r.Context(), who, s))
	if !p.policy.Can(s.Roles, p.access) {
		p.recordDenied(r.Context(), audit.Event{Action: "admin.access", Resource: r.URL.Path, Metadata: map[string]any{"panel": p.id, "permission": string(p.access)}})
		if who.impersonator != "" && p.imp != nil && !isLiveTransport(r) {
			p.impersonationForbidden(w, r)
			return nil, false
		}
		http.Error(w, "forbidden", http.StatusForbidden)
		return nil, false
	}
	return r, true
}

// eventContext re-identifies the caller of a Live event, so a revoked
// session or a role change applies after the subject TTL.
func (p *Panel) eventContext(c *live.Ctx) (context.Context, error) {
	r := c.Request()
	who, s, err := p.identify(r)
	if err != nil {
		return nil, err
	}
	ctx := p.withSubject(c, who, s)
	if rt, ok := r.Context().Value(routeKey).(route); ok {
		ctx = context.WithValue(ctx, routeKey, rt)
	}
	return ctx, nil
}

// authorizeEvent is every Live handler's event gate: the session must still
// be signed in, and the subject must still hold the panel permission and
// the permission of the view.
func (p *Panel) authorizeEvent(ctx context.Context, s *live.Session, ev live.Event) error {
	r := s.Request()
	who, subj, err := p.identify(r)
	if err != nil {
		return &live.EventRejection{Code: live.CodeEventRejected, Message: "not signed in"}
	}
	rt, _ := r.Context().Value(routeKey).(route)
	actx := p.withSubject(ctx, who, subj)
	perms, ok := rt.perms()
	for _, perm := range perms {
		ok = ok && p.policy.Can(subj.Roles, perm)
	}
	if !p.policy.Can(subj.Roles, p.access) || !ok {
		p.recordDenied(actx, audit.Event{Action: "admin.event", Resource: r.URL.Path, Metadata: map[string]any{"panel": p.id, "event": ev.Push}})
		return &live.EventRejection{Code: live.CodeEventRejected, Message: "forbidden"}
	}
	return nil
}
