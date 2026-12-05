// Package handoff moves a signed-in user from a central platform host to
// another host the app serves, such as a customer's own domain. OAuth and
// OIDC providers only redirect to pre-registered callback URLs, so login
// finishes on one host (auth.platform.com); the app then issues a one-time,
// short-lived token bound to the target host and a local return path, and
// redirects the browser to https://<host>/_fletch/handoff?token=... There
// the token is verified and consumed and the app starts a host-only session.
//
//	m, _ := handoff.New(secret, handoff.NewMemoryStore())
//	// on auth.platform.com, after the OAuth callback:
//	to, err := m.Issue(ctx, handoff.IssueRequest{Subject: uid, TargetHost: "shop.example.com", ReturnTo: "/account"})
//	http.Redirect(w, r, to, http.StatusSeeOther)
//	// on every host:
//	mux.Handle(handoff.DefaultPath, m.Handler(func(w http.ResponseWriter, r *http.Request, c handoff.Claims) error {
//		return sessions.Login(w, r, c.Subject, c.Data)
//	}))
//
// A token is signed with HMAC-SHA256, expires after the TTL (default 60
// seconds), redeems only on the host it names, and redeems once: its nonce
// is consumed atomically through a NonceStore. The package uses only the
// standard library.
package handoff

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

const (
	// MinSecretLen is the shortest accepted signing secret.
	MinSecretLen = 32
	// DefaultTTL is how long a token is valid unless WithTTL says otherwise.
	DefaultTTL = 60 * time.Second
	// MaxTTL is the longest TTL WithTTL accepts.
	MaxTTL = 10 * time.Minute
	// DefaultPath is where Issue sends the browser on the target host.
	DefaultPath = "/_fletch/handoff"
	// QueryParam is the query parameter that carries the token.
	QueryParam = "token"

	maxTokenLen    = 4096
	maxReturnToLen = 2048
	macDomain      = "fletch-handoff-v1\x00"
)

var (
	// ErrInvalidToken means the token is missing, malformed, or its
	// signature does not match.
	ErrInvalidToken = errors.New("handoff: invalid token")
	// ErrExpired means the token's time has passed.
	ErrExpired = errors.New("handoff: token expired")
	// ErrHostMismatch means the token was redeemed on a host it does not name.
	ErrHostMismatch = errors.New("handoff: host mismatch")
	// ErrReplayed means the token was already redeemed.
	ErrReplayed = errors.New("handoff: token already used")
	// ErrUnsafeRedirect means the return path is not a local path.
	ErrUnsafeRedirect = errors.New("handoff: unsafe return path")
	// ErrHostNotAllowed means the target host is not a valid host name, or
	// WithAllowHost rejected it.
	ErrHostNotAllowed = errors.New("handoff: host not allowed")
)

// NonceStore records consumed nonces. Consume must be atomic: of any number
// of concurrent calls with one nonce, exactly one reports true, and later
// calls report false until ttl has passed.
//
// cache.Cache has no atomic add-if-absent, so a Get followed by a Set over
// it is not a NonceStore. With several app replicas, back it with something
// that has one: Redis SET key 1 NX PX ttl, or a Postgres
// INSERT ... ON CONFLICT DO NOTHING checked by rows affected.
type NonceStore interface {
	Consume(ctx context.Context, nonce string, ttl time.Duration) (first bool, err error)
}

// IssueRequest is what a token carries.
type IssueRequest struct {
	// Subject is the user to sign in on the target host. Required.
	Subject string
	// TenantID is optional; Redeem returns it so the target host can check
	// it owns the domain.
	TenantID string
	// TargetHost is the host to sign in on, with an optional port that
	// only the redirect URL uses.
	TargetHost string
	// ReturnTo is the local path to land on after sign-in, such as
	// "/account?tab=orders". Default "/".
	ReturnTo string
	// Data is copied into Claims.Data, such as session data.
	Data map[string]string
}

// Claims is a redeemed token.
type Claims struct {
	Subject   string
	TenantID  string
	Host      string
	ReturnTo  string
	Data      map[string]string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

type payload struct {
	V   int               `json:"v"`
	Sub string            `json:"sub"`
	Tid string            `json:"tid,omitempty"`
	Hst string            `json:"host"`
	Ret string            `json:"ret"`
	Dat map[string]string `json:"d,omitempty"`
	Non string            `json:"n"`
	Iat int64             `json:"iat"`
	Exp int64             `json:"exp"`
}

// Option configures a Manager.
type Option func(*Manager)

// WithTTL sets how long a token is valid. New rejects a TTL that is not
// positive or is over MaxTTL.
func WithTTL(d time.Duration) Option { return func(m *Manager) { m.ttl = d } }

// WithClock sets the clock, for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(m *Manager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithAllowHost sets a check that the target host may receive a handoff,
// such as "it is an active domain of this tenant". Issue and Redeem both
// call it with the normalized host; false is ErrHostNotAllowed.
func WithAllowHost(fn func(ctx context.Context, host string) bool) Option {
	return func(m *Manager) { m.allow = fn }
}

// WithPath sets the path Issue redirects to. Default DefaultPath.
func WithPath(p string) Option { return func(m *Manager) { m.path = p } }

// WithScheme sets the scheme of the URL Issue returns. Default "https".
func WithScheme(s string) Option { return func(m *Manager) { m.scheme = s } }

// Manager issues and redeems handoff tokens.
type Manager struct {
	secret []byte
	store  NonceStore
	ttl    time.Duration
	now    func() time.Time
	allow  func(ctx context.Context, host string) bool
	path   string
	scheme string
}

// New returns a Manager that signs with secret, at least MinSecretLen
// bytes, and consumes nonces in store.
func New(secret []byte, store NonceStore, opts ...Option) (*Manager, error) {
	if len(secret) < MinSecretLen {
		return nil, fmt.Errorf("handoff: secret must be at least %d bytes", MinSecretLen)
	}
	if store == nil {
		return nil, errors.New("handoff: nil NonceStore")
	}
	m := &Manager{
		secret: append([]byte(nil), secret...),
		store:  store,
		ttl:    DefaultTTL,
		now:    time.Now,
		path:   DefaultPath,
		scheme: "https",
	}
	for _, o := range opts {
		o(m)
	}
	if m.ttl <= 0 || m.ttl > MaxTTL {
		return nil, fmt.Errorf("handoff: TTL %v is outside (0, %v]", m.ttl, MaxTTL)
	}
	if !strings.HasPrefix(m.path, "/") || strings.HasPrefix(m.path, "//") {
		return nil, fmt.Errorf("handoff: path %q must be an absolute local path", m.path)
	}
	if m.scheme != "https" && m.scheme != "http" {
		return nil, fmt.Errorf("handoff: scheme %q must be http or https", m.scheme)
	}
	return m, nil
}

// Issue returns the URL on req.TargetHost that redeems a new token for req.
func (m *Manager) Issue(ctx context.Context, req IssueRequest) (string, error) {
	if req.Subject == "" {
		return "", errors.New("handoff: empty Subject")
	}
	host, port, ok := splitHost(req.TargetHost)
	if !ok {
		return "", fmt.Errorf("%w: invalid target host %q", ErrHostNotAllowed, req.TargetHost)
	}
	ret := req.ReturnTo
	if ret == "" {
		ret = "/"
	}
	if !SafeReturnTo(ret) {
		return "", fmt.Errorf("%w: %q", ErrUnsafeRedirect, ret)
	}
	if m.allow != nil && !m.allow(ctx, host) {
		return "", fmt.Errorf("%w: %s", ErrHostNotAllowed, host)
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", fmt.Errorf("handoff: nonce: %w", err)
	}
	now := m.now()
	p := payload{
		V: 1, Sub: req.Subject, Tid: req.TenantID, Hst: host, Ret: ret, Dat: req.Data,
		Non: base64.RawURLEncoding.EncodeToString(nonce[:]),
		Iat: now.Unix(), Exp: now.Add(m.ttl).Unix(),
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("handoff: %w", err)
	}
	body := base64.RawURLEncoding.EncodeToString(b)
	token := body + "." + base64.RawURLEncoding.EncodeToString(m.mac(body))
	authority := host
	if port != "" {
		authority += ":" + port
	}
	u := url.URL{Scheme: m.scheme, Host: authority, Path: m.path, RawQuery: QueryParam + "=" + token}
	return u.String(), nil
}

func (m *Manager) mac(body string) []byte {
	h := hmac.New(sha256.New, m.secret)
	h.Write([]byte(macDomain))
	h.Write([]byte(body))
	return h.Sum(nil)
}

// Redeem verifies and consumes the token in r's query. It checks, in
// order: the signature (ErrInvalidToken), expiry (ErrExpired), that r.Host
// is the token's host (ErrHostMismatch), the return path
// (ErrUnsafeRedirect), WithAllowHost (ErrHostNotAllowed), and finally
// consumes the nonce (ErrReplayed). A token that fails an earlier check is
// not consumed, so a redeem attempt on another host cannot burn it.
func (m *Manager) Redeem(ctx context.Context, r *http.Request) (Claims, error) {
	token := r.URL.Query().Get(QueryParam)
	if token == "" || len(token) > maxTokenLen {
		return Claims{}, ErrInvalidToken
	}
	body, sig, ok := strings.Cut(token, ".")
	if !ok {
		return Claims{}, ErrInvalidToken
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, m.mac(body)) {
		return Claims{}, ErrInvalidToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return Claims{}, ErrInvalidToken
	}
	var p payload
	if err := json.Unmarshal(raw, &p); err != nil || p.V != 1 || p.Sub == "" || p.Non == "" {
		return Claims{}, ErrInvalidToken
	}
	now := m.now()
	exp := time.Unix(p.Exp, 0)
	if !now.Before(exp) {
		return Claims{}, ErrExpired
	}
	host, _, ok := splitHost(r.Host)
	if !ok || host != p.Hst {
		return Claims{}, ErrHostMismatch
	}
	if !SafeReturnTo(p.Ret) {
		return Claims{}, ErrUnsafeRedirect
	}
	if m.allow != nil && !m.allow(ctx, host) {
		return Claims{}, ErrHostNotAllowed
	}
	first, err := m.store.Consume(ctx, p.Non, exp.Sub(now))
	if err != nil {
		return Claims{}, fmt.Errorf("handoff: consume nonce: %w", err)
	}
	if !first {
		return Claims{}, ErrReplayed
	}
	return Claims{
		Subject: p.Sub, TenantID: p.Tid, Host: p.Hst, ReturnTo: p.Ret, Data: p.Dat,
		IssuedAt: time.Unix(p.Iat, 0), ExpiresAt: exp,
	}, nil
}

// Handler redeems the token of each GET request, calls login to start the
// session, and redirects to the token's return path with 303 See Other.
// A token that does not redeem gets 403 and a NonceStore failure 503. A
// login error gets 500, or 403 when it wraps one of this package's errors,
// so login can refuse with, for example, ErrHostNotAllowed. Responses carry
// Cache-Control: no-store and Referrer-Policy: no-referrer, since the token
// is in the URL.
func (m *Manager) Handler(login func(w http.ResponseWriter, r *http.Request, c Claims) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		c, err := m.Redeem(r.Context(), r)
		switch {
		case err == nil:
		case isRejection(err):
			http.Error(w, http.StatusText(http.StatusForbidden), http.StatusForbidden)
			return
		default:
			http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			return
		}
		if err := login(w, r, c); err != nil {
			code := http.StatusInternalServerError
			if isRejection(err) {
				code = http.StatusForbidden
			}
			http.Error(w, http.StatusText(code), code)
			return
		}
		http.Redirect(w, r, c.ReturnTo, http.StatusSeeOther)
	})
}

func isRejection(err error) bool {
	for _, e := range []error{ErrInvalidToken, ErrExpired, ErrHostMismatch, ErrReplayed, ErrUnsafeRedirect, ErrHostNotAllowed} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// SafeReturnTo reports whether p is a path a redirect may send the browser
// to without leaving the host: it starts with a single "/", has no
// backslash, control character, scheme, or host, and is at most 2048 bytes.
func SafeReturnTo(p string) bool {
	if p == "" || len(p) > maxReturnToLen || p[0] != '/' {
		return false
	}
	if len(p) > 1 && (p[1] == '/' || p[1] == '\\') {
		return false
	}
	for i := 0; i < len(p); i++ {
		if c := p[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	u, err := url.Parse(p)
	return err == nil && u.Scheme == "" && u.Host == "" && u.User == nil && u.Opaque == ""
}

// splitHost normalizes a Host header value as routing does: the port is
// split off, one trailing dot dropped, and the name lowercased. It accepts
// DNS names of letters, digits, and hyphens, and IP addresses (IPv6 in
// brackets, returned in brackets).
func splitHost(h string) (host, port string, ok bool) {
	if h == "" || len(h) > 300 {
		return "", "", false
	}
	if h[0] == '[' {
		end := strings.IndexByte(h, ']')
		if end < 0 {
			return "", "", false
		}
		addr, err := netip.ParseAddr(h[1:end])
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return "", "", false
		}
		rest := h[end+1:]
		if rest != "" {
			if rest[0] != ':' || !validPort(rest[1:]) {
				return "", "", false
			}
			port = rest[1:]
		}
		return "[" + addr.String() + "]", port, true
	}
	host = h
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		if !validPort(h[i+1:]) {
			return "", "", false
		}
		host, port = h[:i], h[i+1:]
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || len(host) > 253 {
		return "", "", false
	}
	allDigits := true
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", "", false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			switch {
			case c >= '0' && c <= '9':
			case c >= 'a' && c <= 'z', c == '-':
				allDigits = false
			default:
				return "", "", false
			}
		}
	}
	if allDigits {
		if _, err := netip.ParseAddr(host); err != nil {
			return "", "", false
		}
	}
	return host, port, true
}

func validPort(p string) bool {
	if p == "" || len(p) > 5 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}
