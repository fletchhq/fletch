package auth

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"maps"
	"sync"
	"time"
)

// Session is server-side state for one signed-in browser.
type Session struct {
	ID        string            `json:"id"`
	Subject   string            `json:"subject"`
	Data      map[string]string `json:"data,omitempty"`
	ExpiresAt time.Time         `json:"expires_at"`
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
	return s
}

// SessionOption configures a session store.
type SessionOption func(*sessionConfig)

type sessionConfig struct {
	now      func() time.Time
	table    string
	postgres bool
}

// WithClock sets the clock used for expiry, for deterministic tests.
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

type memorySessions struct {
	cfg sessionConfig
	mu  sync.Mutex
	m   map[string]Session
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
	s.m[sess.ID] = sess.clone()
	s.mu.Unlock()
	return nil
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

func (s *memorySessions) Describe() Description {
	return Description{Provider: "auth.memorysessions"}
}
