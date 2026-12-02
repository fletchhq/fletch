package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// MinSecretLen is the shortest accepted HMAC secret.
const MinSecretLen = 32

// CookieOption configures a SessionCookie.
type CookieOption func(*SessionCookie)

// WithCookieName sets the cookie name. The default is "fletch_session".
func WithCookieName(name string) CookieOption { return func(c *SessionCookie) { c.name = name } }

// WithSecure sets the Secure attribute. It defaults to true; turn it off only
// for plain-HTTP local development.
func WithSecure(secure bool) CookieOption { return func(c *SessionCookie) { c.secure = secure } }

// WithPath sets the cookie path. The default is "/".
func WithPath(p string) CookieOption { return func(c *SessionCookie) { c.path = p } }

// WithTTL sets the session lifetime used by Login. The default is 30 days.
func WithTTL(d time.Duration) CookieOption { return func(c *SessionCookie) { c.ttl = d } }

// WithCookieClock sets the clock used for session expiry. Give it the clock
// of the session store (auth.WithClock); two clocks that differ make every
// request after login look signed out. SessionCookies made by
// fletch.App.SessionCookie share the app's clock.
func WithCookieClock(now func() time.Time) CookieOption {
	return func(c *SessionCookie) {
		if now != nil {
			c.now = now
		}
	}
}

// SessionCookie authenticates requests with an HMAC-SHA256 signed cookie that
// carries a session id; the session itself lives in a SessionStore. It
// implements Authenticator.
type SessionCookie struct {
	store  SessionStore
	secret []byte
	name   string
	path   string
	secure bool
	ttl    time.Duration
	now    func() time.Time
}

// NewSessionCookie returns a SessionCookie that signs with secret, which must
// be at least MinSecretLen bytes.
func NewSessionCookie(store SessionStore, secret []byte, opts ...CookieOption) (*SessionCookie, error) {
	if store == nil {
		return nil, errors.New("auth: nil session store")
	}
	if len(secret) < MinSecretLen {
		return nil, errors.New("auth: session secret must be at least 32 bytes")
	}
	c := &SessionCookie{
		store: store, secret: append([]byte(nil), secret...),
		name: "fletch_session", path: "/", secure: true, ttl: 30 * 24 * time.Hour, now: time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

func (c *SessionCookie) sign(id string) string {
	mac := hmac.New(sha256.New, c.secret)
	mac.Write([]byte(id))
	return id + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (c *SessionCookie) unsign(v string) (string, bool) {
	i := strings.LastIndexByte(v, '.')
	if i <= 0 {
		return "", false
	}
	id := v[:i]
	if !hmac.Equal([]byte(c.sign(id)), []byte(v)) {
		return "", false
	}
	return id, true
}

func (c *SessionCookie) cookie(value string, expires time.Time, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name: c.name, Value: value, Path: c.path, Expires: expires, MaxAge: maxAge,
		HttpOnly: true, Secure: c.secure, SameSite: http.SameSiteLaxMode,
	}
}

// Login creates a session for subject, stores it, and sets the cookie on w.
// The session the request's cookie names, if any, is deleted: a login never
// leaves an earlier session usable by whoever else holds its cookie.
func (c *SessionCookie) Login(w http.ResponseWriter, r *http.Request, subject string, data map[string]string) error {
	if ck, err := r.Cookie(c.name); err == nil {
		if old, ok := c.unsign(ck.Value); ok {
			if err := c.store.Delete(r.Context(), old); err != nil {
				return err
			}
		}
	}
	id, err := NewSessionID()
	if err != nil {
		return err
	}
	exp := c.now().Add(c.ttl)
	if err := c.store.Save(r.Context(), Session{ID: id, Subject: subject, Data: data, ExpiresAt: exp}); err != nil {
		return err
	}
	http.SetCookie(w, c.cookie(c.sign(id), exp, int(c.ttl/time.Second)))
	return nil
}

// Logout deletes the request's session and clears the cookie.
func (c *SessionCookie) Logout(w http.ResponseWriter, r *http.Request) error {
	if ck, err := r.Cookie(c.name); err == nil {
		if id, ok := c.unsign(ck.Value); ok {
			if err := c.store.Delete(r.Context(), id); err != nil {
				return err
			}
		}
	}
	http.SetCookie(w, c.cookie("", time.Unix(0, 0), -1))
	return nil
}

// Authenticate returns the subject of the request's session, or
// ErrUnauthenticated when the cookie is missing, forged, or expired.
func (c *SessionCookie) Authenticate(r *http.Request) (string, error) {
	sess, err := c.AuthenticateSession(r)
	if err != nil {
		return "", err
	}
	return sess.Subject, nil
}

// AuthenticateSession is Authenticate returning the whole session.
func (c *SessionCookie) AuthenticateSession(r *http.Request) (Session, error) {
	ck, err := r.Cookie(c.name)
	if err != nil {
		return Session{}, ErrUnauthenticated
	}
	id, ok := c.unsign(ck.Value)
	if !ok {
		return Session{}, ErrUnauthenticated
	}
	sess, err := c.store.Load(r.Context(), id)
	if errors.Is(err, ErrNotFound) {
		return Session{}, ErrUnauthenticated
	}
	if err != nil {
		return Session{}, err
	}
	return sess, nil
}

// Session returns the request's loaded session, so an app can read its id
// and Data. ok is false when the request has no valid session.
func (c *SessionCookie) Session(r *http.Request) (Session, bool) {
	if s, ok := SessionFromContext(r.Context()); ok {
		return s, true
	}
	sess, err := c.AuthenticateSession(r)
	return sess, err == nil
}

// Describe reports the provider for AX inspection. The signing secret is
// never included.
func (c *SessionCookie) Describe() Description {
	return Description{Provider: "auth.sessioncookie", Settings: map[string]string{
		"cookie":    c.name,
		"secure":    strconv.FormatBool(c.secure),
		"same_site": "Lax",
		"http_only": "true",
		"signing":   "hmac-sha256",
		"secret":    Redacted,
		"store":     c.store.Describe().Provider,
	}}
}
