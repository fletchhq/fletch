// Package signedurl makes and checks HMAC-SHA256 signed, expiring URLs, for
// email verification, unsubscribe, and "this was not me" links. It uses only
// the standard library.
//
//	s, _ := signedurl.New(secret)
//	link, _ := s.Sign("https://example.com/verify?user=7", time.Hour)
//	mux.Handle("/verify", s.RequireSignature()(handler))
//
// The signature covers the path and every query parameter but not the scheme
// or host, so a link survives a proxy or a host change.
package signedurl

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// MinSecretLen is the shortest accepted HMAC secret.
const MinSecretLen = 32

var (
	// ErrMissingSignature means the URL has no sig or expires parameter.
	ErrMissingSignature = errors.New("signedurl: missing signature")
	// ErrInvalidSignature means the URL was altered or signed with another secret.
	ErrInvalidSignature = errors.New("signedurl: invalid signature")
	// ErrExpired means the signature is valid but its time has passed.
	ErrExpired = errors.New("signedurl: expired")
)

// Option configures a Signer.
type Option func(*Signer)

// WithClock sets the clock, for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(s *Signer) {
		if now != nil {
			s.now = now
		}
	}
}

// Signer signs and verifies URLs.
type Signer struct {
	secret []byte
	now    func() time.Time
}

// New returns a Signer for secret, which must be at least MinSecretLen bytes.
func New(secret []byte, opts ...Option) (*Signer, error) {
	if len(secret) < MinSecretLen {
		return nil, errors.New("signedurl: secret must be at least 32 bytes")
	}
	s := &Signer{secret: append([]byte(nil), secret...), now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// canonical is the escaped path and the escaped query pairs without sig,
// sorted by key. Repeated values of one key keep their order, since
// handlers read them in order.
func canonical(path string, q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		if k != "sig" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	var pairs []string
	for _, k := range keys {
		for _, v := range q[k] {
			pairs = append(pairs, url.QueryEscape(k)+"="+url.QueryEscape(v))
		}
	}
	return path + "?" + strings.Join(pairs, "&")
}

func (s *Signer) mac(msg string) []byte {
	m := hmac.New(sha256.New, s.secret)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

// Sign returns rawURL with expires and sig parameters added, valid for ttl.
func (s *Signer) Sign(rawURL string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		return "", errors.New("signedurl: ttl must be positive")
	}
	return s.SignAt(rawURL, s.now().Add(ttl))
}

// SignAt is Sign with an absolute expiry.
func (s *Signer) SignAt(rawURL string, expires time.Time) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", err
	}
	q.Del("sig")
	q.Set("expires", strconv.FormatInt(expires.Unix(), 10))
	sig := base64.RawURLEncoding.EncodeToString(s.mac(canonical(u.EscapedPath(), q)))
	u.RawQuery = q.Encode() + "&sig=" + sig
	return u.String(), nil
}

func (s *Signer) verify(escapedPath, rawQuery string) error {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return ErrInvalidSignature
	}
	if len(q["sig"]) > 1 || len(q["expires"]) > 1 {
		return ErrInvalidSignature
	}
	sig, exp := q.Get("sig"), q.Get("expires")
	if sig == "" || exp == "" {
		return ErrMissingSignature
	}
	want := base64.RawURLEncoding.EncodeToString(s.mac(canonical(escapedPath, q)))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(want)) != 1 {
		return ErrInvalidSignature
	}
	unix, err := strconv.ParseInt(exp, 10, 64)
	if err != nil {
		return ErrInvalidSignature
	}
	if !s.now().Before(time.Unix(unix, 0)) {
		return ErrExpired
	}
	return nil
}

// Verify checks the signature and expiry of the request's URL.
func (s *Signer) Verify(r *http.Request) error {
	return s.verify(r.URL.EscapedPath(), r.URL.RawQuery)
}

// VerifyURL checks the signature and expiry of rawURL.
func (s *Signer) VerifyURL(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ErrInvalidSignature
	}
	return s.verify(u.EscapedPath(), u.RawQuery)
}

// RequireSignature returns middleware that serves only requests with a valid,
// unexpired signature. A missing signature is a 401; an invalid or expired
// one is a 403. onErr, when given, answers instead and learns why.
func (s *Signer) RequireSignature(onErr ...func(w http.ResponseWriter, r *http.Request, err error)) func(http.Handler) http.Handler {
	fail := func(w http.ResponseWriter, r *http.Request, err error) {
		code := http.StatusForbidden
		if errors.Is(err, ErrMissingSignature) {
			code = http.StatusUnauthorized
		}
		http.Error(w, http.StatusText(code), code)
	}
	if len(onErr) > 0 && onErr[0] != nil {
		fail = onErr[0]
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := s.Verify(r); err != nil {
				fail(w, r, err)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}
