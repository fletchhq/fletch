// Package apikey issues and verifies prefixed API keys. A key is shown once
// when created; only its SHA-256 hash is stored, so a leaked database does not
// leak usable keys. Keys carry scopes, may expire, and can be revoked. It
// depends only on the standard library.
package apikey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

var (
	// ErrInvalidKey means the key is malformed, unknown, expired or revoked.
	// The distinction is not exposed, so a caller cannot probe for keys.
	ErrInvalidKey = errors.New("apikey: invalid key")
	// ErrMissingScope means the key lacks a required scope.
	ErrMissingScope = errors.New("apikey: missing scope")
	// ErrNotFound is returned by a Store for an unknown ID or hash.
	ErrNotFound = errors.New("apikey: not found")
)

// DefaultPrefix is the key prefix when none is set.
const DefaultPrefix = "fl_live_"

// Record is a stored key. It never holds the key itself.
type Record struct {
	// ID identifies the key for listing and revoking. It is not secret.
	ID string
	// Hash is the lowercase hex SHA-256 of the full key.
	Hash string
	// Hint is the last four characters of the key, for display.
	Hint      string
	Name      string
	Subject   string
	Scopes    []string
	CreatedAt time.Time
	ExpiresAt time.Time
	RevokedAt time.Time
}

// HasScope reports whether the key grants scope. A scope of "*" grants
// everything and "read:*" grants every scope that starts with "read:".
func (r Record) HasScope(scope string) bool {
	for _, s := range r.Scopes {
		if s == "*" || s == scope {
			return true
		}
		if p, ok := strings.CutSuffix(s, "*"); ok && strings.HasSuffix(p, ":") && strings.HasPrefix(scope, p) {
			return true
		}
	}
	return false
}

// Active reports whether the key is neither revoked nor expired at now.
func (r Record) Active(now time.Time) bool {
	if !r.RevokedAt.IsZero() && !now.Before(r.RevokedAt) {
		return false
	}
	return r.ExpiresAt.IsZero() || now.Before(r.ExpiresAt)
}

// Store persists key records.
type Store interface {
	// Create stores a record. IDs and hashes are unique.
	Create(ctx context.Context, r Record) error
	// GetByHash returns the record with the hash, or ErrNotFound.
	GetByHash(ctx context.Context, hash string) (Record, error)
	// Revoke marks the key revoked at the given time, or returns ErrNotFound.
	Revoke(ctx context.Context, id string, at time.Time) error
}

// MemoryStore is a Store for one process, for tests and small apps.
type MemoryStore struct {
	mu     sync.Mutex
	byHash map[string]*Record
	byID   map[string]*Record
}

// NewMemoryStore returns an empty store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{byHash: map[string]*Record{}, byID: map[string]*Record{}}
}

// Create implements Store.
func (m *MemoryStore) Create(_ context.Context, r Record) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.byID[r.ID] != nil || m.byHash[r.Hash] != nil {
		return errors.New("apikey: duplicate key")
	}
	r.Scopes = append([]string(nil), r.Scopes...)
	m.byID[r.ID], m.byHash[r.Hash] = &r, &r
	return nil
}

// GetByHash implements Store.
func (m *MemoryStore) GetByHash(_ context.Context, hash string) (Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.byHash[hash]
	if r == nil {
		return Record{}, ErrNotFound
	}
	out := *r
	out.Scopes = append([]string(nil), r.Scopes...)
	return out, nil
}

// Revoke implements Store.
func (m *MemoryStore) Revoke(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.byID[id]
	if r == nil {
		return ErrNotFound
	}
	if r.RevokedAt.IsZero() {
		r.RevokedAt = at
	}
	return nil
}

// Hash returns the storage hash of a key.
func Hash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Generate returns a new random key: the prefix and 32 random bytes in
// base64url. Use it directly with your own storage, or let Manager.Create
// do it.
func Generate(prefix string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

// Manager creates and verifies keys against a Store.
type Manager struct {
	// Store holds the records. Required.
	Store Store
	// Prefix starts every key, such as "fl_live_" or "fl_test_". Default
	// DefaultPrefix. Verify rejects keys without it before touching the
	// store.
	Prefix string
	// Now overrides the clock for tests.
	Now func() time.Time
}

func (m *Manager) prefix() string {
	if m.Prefix == "" {
		return DefaultPrefix
	}
	return m.Prefix
}

func (m *Manager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// CreateParams describe a new key.
type CreateParams struct {
	Name      string
	Subject   string
	Scopes    []string
	ExpiresAt time.Time
}

// Create makes a key and stores its hash. The returned key is the only copy:
// show it to the user once.
func (m *Manager) Create(ctx context.Context, p CreateParams) (string, Record, error) {
	key, err := Generate(m.prefix())
	if err != nil {
		return "", Record{}, err
	}
	var id [8]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", Record{}, err
	}
	rec := Record{
		ID: "key_" + hex.EncodeToString(id[:]), Hash: Hash(key), Hint: key[len(key)-4:],
		Name: p.Name, Subject: p.Subject, Scopes: append([]string(nil), p.Scopes...),
		CreatedAt: m.now().UTC(), ExpiresAt: p.ExpiresAt,
	}
	if err := m.Store.Create(ctx, rec); err != nil {
		return "", Record{}, err
	}
	return key, rec, nil
}

// Verify checks a presented key and returns its record. Every failure
// returns ErrInvalidKey (a store failure is returned as is). The stored hash
// is compared in constant time.
func (m *Manager) Verify(ctx context.Context, key string) (Record, error) {
	if !strings.HasPrefix(key, m.prefix()) || len(key) > 256 {
		return Record{}, ErrInvalidKey
	}
	hash := Hash(key)
	rec, err := m.Store.GetByHash(ctx, hash)
	if errors.Is(err, ErrNotFound) {
		return Record{}, ErrInvalidKey
	}
	if err != nil {
		return Record{}, err
	}
	if subtle.ConstantTimeCompare([]byte(rec.Hash), []byte(hash)) != 1 || !rec.Active(m.now()) {
		return Record{}, ErrInvalidKey
	}
	return rec, nil
}

// Revoke revokes the key with the given ID, effective now.
func (m *Manager) Revoke(ctx context.Context, id string) error {
	return m.Store.Revoke(ctx, id, m.now())
}

// Authorize verifies key and requires every scope.
func (m *Manager) Authorize(ctx context.Context, key string, scopes ...string) (Record, error) {
	rec, err := m.Verify(ctx, key)
	if err != nil {
		return Record{}, err
	}
	for _, s := range scopes {
		if !rec.HasScope(s) {
			return rec, fmt.Errorf("%w: %s", ErrMissingScope, s)
		}
	}
	return rec, nil
}

type ctxKey struct{}

// WithRecord returns a context that carries the verified key record.
func WithRecord(ctx context.Context, r Record) context.Context {
	return context.WithValue(ctx, ctxKey{}, r)
}

// FromContext returns the record Middleware stored.
func FromContext(ctx context.Context) (Record, bool) {
	r, ok := ctx.Value(ctxKey{}).(Record)
	return r, ok
}

// KeyFromRequest returns the key in the X-API-Key header, or in an
// "Authorization: Bearer" header.
func KeyFromRequest(r *http.Request) (string, bool) {
	if k := strings.TrimSpace(r.Header.Get("X-API-Key")); k != "" {
		return k, true
	}
	if h := r.Header.Get("Authorization"); len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		if k := strings.TrimSpace(h[7:]); k != "" {
			return k, true
		}
	}
	return "", false
}

// MiddlewareOption configures Middleware.
type MiddlewareOption func(*mwConfig)

type mwConfig struct {
	optional bool
	scopes   []string
}

// Optional lets requests without a key through. A key that is present but
// invalid is still rejected.
func Optional() MiddlewareOption { return func(c *mwConfig) { c.optional = true } }

// RequireScopes answers 403 unless the key grants every scope.
func RequireScopes(scopes ...string) MiddlewareOption {
	return func(c *mwConfig) { c.scopes = append(c.scopes, scopes...) }
}

// Middleware verifies the request's key with m and stores the record in the
// context. A missing or invalid key is 401; a valid key without a required
// scope is 403. Store failures are 500.
func Middleware(m *Manager, opts ...MiddlewareOption) func(http.Handler) http.Handler {
	var cfg mwConfig
	for _, o := range opts {
		o(&cfg)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key, ok := KeyFromRequest(r)
			if !ok {
				if cfg.optional {
					next.ServeHTTP(w, r)
					return
				}
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			rec, err := m.Authorize(r.Context(), key, cfg.scopes...)
			switch {
			case err == nil:
			case errors.Is(err, ErrInvalidKey):
				w.Header().Set("WWW-Authenticate", "Bearer")
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			case errors.Is(err, ErrMissingScope):
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			default:
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithRecord(r.Context(), rec)))
		})
	}
}

// RequireScope returns middleware for use after Middleware that answers 403
// unless the verified key grants every scope. Without a key it answers 401.
func RequireScope(scopes ...string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec, ok := FromContext(r.Context())
			if !ok {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			for _, s := range scopes {
				if !rec.HasScope(s) {
					http.Error(w, "forbidden", http.StatusForbidden)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
