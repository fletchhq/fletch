package jwt

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

// Token use values stored in the token_use claim.
const (
	UseAccess  = "access"
	UseRefresh = "refresh"
)

// ErrRefreshReused means a refresh token was presented twice. Treat it as a
// stolen token: revoke the user's sessions.
var ErrRefreshReused = errors.New("jwt: refresh token already used")

// Pair is an access token and its refresh token.
type Pair struct {
	AccessToken    string    `json:"access_token"`
	RefreshToken   string    `json:"refresh_token"`
	AccessExpires  time.Time `json:"access_expires"`
	RefreshExpires time.Time `json:"refresh_expires"`
}

// RefreshStore remembers used refresh tokens so each works once.
type RefreshStore interface {
	// Consume records the token ID and reports whether this is its first use.
	// Entries may be dropped after expires.
	Consume(ctx context.Context, id string, expires time.Time) (bool, error)
}

// MemoryRefreshStore is a RefreshStore for one process.
type MemoryRefreshStore struct {
	mu   sync.Mutex
	used map[string]time.Time
	now  func() time.Time
}

// NewMemoryRefreshStore returns an empty store.
func NewMemoryRefreshStore() *MemoryRefreshStore {
	return &MemoryRefreshStore{used: map[string]time.Time{}, now: time.Now}
}

// Consume implements RefreshStore.
func (s *MemoryRefreshStore) Consume(_ context.Context, id string, expires time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if _, dup := s.used[id]; dup {
		return false, nil
	}
	if len(s.used) >= 4096 {
		for k, exp := range s.used {
			if now.After(exp) {
				delete(s.used, k)
			}
		}
	}
	s.used[id] = expires
	return true, nil
}

// Issuer mints access and refresh token pairs and rotates them.
type Issuer struct {
	// Key signs both tokens. Required.
	Key Key
	// Issuer and Audience are set on every token.
	Issuer   string
	Audience []string
	// AccessTTL defaults to 15 minutes, RefreshTTL to 30 days.
	AccessTTL, RefreshTTL time.Duration
	// Store, when set, makes each refresh token single-use.
	Store RefreshStore
	// Now overrides the clock for tests.
	Now func() time.Time
}

func (i *Issuer) now() time.Time {
	if i.Now != nil {
		return i.Now()
	}
	return time.Now()
}

func newID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// Issue returns a new pair for subject. extra claims go on both tokens.
func (i *Issuer) Issue(subject string, extra map[string]any) (Pair, error) {
	if subject == "" {
		return Pair{}, errors.New("jwt: empty subject")
	}
	at, rt := i.AccessTTL, i.RefreshTTL
	if at <= 0 {
		at = 15 * time.Minute
	}
	if rt <= 0 {
		rt = 30 * 24 * time.Hour
	}
	now := i.now().UTC()
	mk := func(use string, ttl time.Duration) (string, time.Time, error) {
		id, err := newID()
		if err != nil {
			return "", time.Time{}, err
		}
		x := map[string]any{"token_use": use}
		for k, v := range extra {
			if !registered[k] && k != "token_use" {
				x[k] = v
			}
		}
		exp := now.Add(ttl)
		tok, err := Sign(Claims{Issuer: i.Issuer, Subject: subject, Audience: i.Audience, Expiry: exp, IssuedAt: now, ID: id, Extra: x}, i.Key)
		return tok, exp, err
	}
	var p Pair
	var err error
	if p.AccessToken, p.AccessExpires, err = mk(UseAccess, at); err != nil {
		return Pair{}, err
	}
	if p.RefreshToken, p.RefreshExpires, err = mk(UseRefresh, rt); err != nil {
		return Pair{}, err
	}
	return p, nil
}

// Refresh verifies a refresh token, marks it used, and returns a new pair
// with the same subject and extra claims. An access token is rejected, and
// with a Store a second use returns ErrRefreshReused.
func (i *Issuer) Refresh(ctx context.Context, refreshToken string) (Pair, error) {
	v := &Verifier{Keys: Keys{i.Key}, Issuer: i.Issuer, Use: UseRefresh, Now: i.Now}
	if len(i.Audience) > 0 {
		v.Audience = i.Audience[0]
	}
	c, err := v.Verify(ctx, refreshToken)
	if err != nil {
		return Pair{}, err
	}
	if i.Store != nil {
		if c.ID == "" {
			return Pair{}, invalid("refresh token has no jti")
		}
		first, err := i.Store.Consume(ctx, c.ID, c.Expiry)
		if err != nil {
			return Pair{}, err
		}
		if !first {
			return Pair{}, ErrRefreshReused
		}
	}
	return i.Issue(c.Subject, c.Extra)
}

// Verifier returns a Verifier for this issuer's access tokens.
func (i *Issuer) Verifier() *Verifier {
	v := &Verifier{Keys: Keys{i.Key}, Issuer: i.Issuer, Now: i.Now}
	if len(i.Audience) > 0 {
		v.Audience = i.Audience[0]
	}
	return v
}
