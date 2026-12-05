package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"
)

// Session is server-side state for one signed-in browser.
type Session struct {
	ID        string            `json:"id"`
	Subject   string            `json:"subject"`
	Data      map[string]string `json:"data,omitempty"`
	ExpiresAt time.Time         `json:"expires_at"`
	// AuthTime is when the user last proved who they are (OIDC auth_time).
	// SessionCookie sets it at login and caps sliding expiry from it.
	AuthTime time.Time `json:"auth_time,omitzero"`
	// AMR lists the authentication methods used, such as "pwd" and "mfa".
	AMR []string `json:"amr,omitempty"`
	// CreatedAt is when the session was issued.
	CreatedAt time.Time `json:"created_at,omitzero"`
	// LastSeenAt is when the session last authenticated a request, kept to
	// within a minute by stores that implement SessionManager.
	LastSeenAt time.Time `json:"last_seen_at,omitzero"`
	// IP is the client address of the last request that wrote the session.
	IP string `json:"ip,omitempty"`
	// UserAgent is the User-Agent of the login request, cut to 512 bytes.
	UserAgent string `json:"user_agent,omitempty"`
	// ImpersonatorID is the real user behind an impersonation session;
	// Subject is the user being impersonated. See Impersonation.
	ImpersonatorID string `json:"impersonator_id,omitempty"`
	// ImpersonatorSessionID is the impersonator's own session, kept while
	// they impersonate and restored by Impersonation.Stop. Revoking it ends
	// the impersonation.
	ImpersonatorSessionID string `json:"impersonator_session_id,omitempty"`
}

// SessionActivity is what SessionManager.TouchActivity writes.
type SessionActivity struct {
	LastSeenAt time.Time
	// IP replaces the session's IP unless it is empty.
	IP string
	// ExpiresAt replaces the session's expiry unless it is zero.
	ExpiresAt time.Time
}

// SessionManager is an optional extension of UserSessionStore for stores
// that back a "your devices" page. MemorySessions and DBSessions implement
// it; SessionCookie falls back to ListByUser and Delete for other
// UserSessionStores, and then does not record LastSeenAt.
type SessionManager interface {
	UserSessionStore
	// TouchActivity records activity on an existing, unexpired session
	// without rewriting it. A missing or expired id is ErrNotFound.
	TouchActivity(ctx context.Context, id string, a SessionActivity) error
	// RevokeOthers deletes every session of userID except keepID and
	// returns the ids it deleted.
	RevokeOthers(ctx context.Context, userID, keepID string) ([]string, error)
}

// SessionStore persists sessions. Implementations must not do I/O in their
// constructors.
type SessionStore interface {
	// Load returns the session, or ErrNotFound when it is missing or expired.
	Load(ctx context.Context, id string) (Session, error)
	// Save creates or replaces the session with s.ID.
	Save(ctx context.Context, s Session) error
	// Delete removes the session. Deleting a missing id is not an error.
	Delete(ctx context.Context, id string) error
	// Describe reports the provider for AX inspection.
	Describe() Description
}

// UserSessionStore is an optional extension of SessionStore for stores that
// can find sessions by user. A user is the Session.Subject. Check for it
// with a type assertion; MemorySessions, DBSessions, and auth/redis
// implement it.
type UserSessionStore interface {
	SessionStore
	// DeleteByUser removes every session of userID. A user with none is
	// not an error.
	DeleteByUser(ctx context.Context, userID string) error
	// ListByUser returns the live sessions of userID, soonest expiry
	// first, then by id.
	ListByUser(ctx context.Context, userID string) ([]Session, error)
}

// SessionToucher is an optional extension of SessionStore for stores that
// can move a session's expiry without rewriting it. SessionCookie uses it
// for sliding expiry so a request that loaded a session just before a
// concurrent Logout or RevokeUser cannot write the revoked session back.
// MemorySessions, DBSessions, and auth/redis implement it.
type SessionToucher interface {
	// Touch sets the expiry of an existing, unexpired session to exp. It
	// never creates a session: a missing or expired id is ErrNotFound.
	Touch(ctx context.Context, id string, exp time.Time) error
}

// SessionPruner is an optional extension of SessionStore for stores that
// keep expired sessions until they are read. MemorySessions and DBSessions
// implement it; auth/redis expires keys on the server instead.
type SessionPruner interface {
	// Prune deletes every session that has expired at before and reports
	// how many it deleted.
	Prune(ctx context.Context, before time.Time) (int64, error)
}

// SortSessions orders sessions by expiry (no expiry last), then id. Store
// implementations use it to give ListByUser a stable order.
func SortSessions(ss []Session) {
	sort.Slice(ss, func(i, j int) bool {
		a, b := ss[i], ss[j]
		switch {
		case a.ExpiresAt.IsZero() != b.ExpiresAt.IsZero():
			return !a.ExpiresAt.IsZero()
		case !a.ExpiresAt.Equal(b.ExpiresAt):
			return a.ExpiresAt.Before(b.ExpiresAt)
		}
		return a.ID < b.ID
	})
}

// NewSessionID returns 256 random bits as hex.
func NewSessionID() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func (s Session) expired(now time.Time) bool {
	return !s.ExpiresAt.IsZero() && !now.Before(s.ExpiresAt)
}

func (s Session) clone() Session {
	s.Data = maps.Clone(s.Data)
	s.AMR = slices.Clone(s.AMR)
	return s
}

// SessionOption configures a session store.
type SessionOption func(*sessionConfig)

type sessionConfig struct {
	now      func() time.Time
	table    string
	postgres bool
}

// WithClock sets the clock used for expiry. A store and the SessionCookie
// that issues its sessions must read the same clock (see WithCookieClock),
// or a cookie can carry an expiry the store already considers past;
// fletch.WithClock passes one clock to the defaults it builds.
func WithClock(now func() time.Time) SessionOption {
	return func(c *sessionConfig) {
		if now != nil {
			c.now = now
		}
	}
}

func newSessionConfig(opts []SessionOption) sessionConfig {
	c := sessionConfig{now: time.Now, table: "fletch_sessions"}
	for _, o := range opts {
		o(&c)
	}
	return c
}

// memorySweepInterval is how often Save also drops every expired session,
// so sessions that are never read again do not pile up.
const memorySweepInterval = time.Minute

type memorySessions struct {
	cfg       sessionConfig
	mu        sync.Mutex
	m         map[string]Session
	lastSweep time.Time
}

// MemorySessions returns an in-process session store.
func MemorySessions(opts ...SessionOption) SessionStore {
	return &memorySessions{cfg: newSessionConfig(opts), m: map[string]Session{}}
}

func (s *memorySessions) Load(ctx context.Context, id string) (Session, error) {
	if err := ctx.Err(); err != nil {
		return Session{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[id]
	if !ok {
		return Session{}, ErrNotFound
	}
	if sess.expired(s.cfg.now()) {
		delete(s.m, id)
		return Session{}, ErrNotFound
	}
	return sess.clone(), nil
}

func (s *memorySessions) Save(ctx context.Context, sess Session) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := s.cfg.now(); now.Sub(s.lastSweep) >= memorySweepInterval {
		s.pruneLocked(now)
		s.lastSweep = now
	}
	s.m[sess.ID] = sess.clone()
	return nil
}

func (s *memorySessions) Touch(ctx context.Context, id string, exp time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[id]
	if !ok {
		return ErrNotFound
	}
	if sess.expired(s.cfg.now()) {
		delete(s.m, id)
		return ErrNotFound
	}
	sess.ExpiresAt = exp
	s.m[id] = sess
	return nil
}

func (s *memorySessions) TouchActivity(ctx context.Context, id string, a SessionActivity) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.m[id]
	if !ok {
		return ErrNotFound
	}
	if sess.expired(s.cfg.now()) {
		delete(s.m, id)
		return ErrNotFound
	}
	sess.LastSeenAt = a.LastSeenAt
	if a.IP != "" {
		sess.IP = a.IP
	}
	if !a.ExpiresAt.IsZero() {
		sess.ExpiresAt = a.ExpiresAt
	}
	s.m[id] = sess
	return nil
}

func (s *memorySessions) RevokeOthers(ctx context.Context, userID, keepID string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, sess := range s.m {
		if sess.Subject == userID && id != keepID {
			delete(s.m, id)
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func (s *memorySessions) Prune(ctx context.Context, before time.Time) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneLocked(before), nil
}

func (s *memorySessions) pruneLocked(before time.Time) int64 {
	var n int64
	for id, sess := range s.m {
		if sess.expired(before) {
			delete(s.m, id)
			n++
		}
	}
	return n
}

func (s *memorySessions) Delete(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.m, id)
	s.mu.Unlock()
	return nil
}

func (s *memorySessions) DeleteByUser(ctx context.Context, userID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, sess := range s.m {
		if sess.Subject == userID {
			delete(s.m, id)
		}
	}
	return nil
}

func (s *memorySessions) ListByUser(ctx context.Context, userID string) ([]Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.now()
	var out []Session
	for id, sess := range s.m {
		if sess.Subject != userID {
			continue
		}
		if sess.expired(now) {
			delete(s.m, id)
			continue
		}
		out = append(out, sess.clone())
	}
	SortSessions(out)
	return out, nil
}

func (s *memorySessions) Describe() Description {
	return Description{Provider: "auth.memorysessions"}
}
