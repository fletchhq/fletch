package auth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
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

// WithIdleTimeout makes sessions slide: each one expires d after its last
// authenticated request instead of WithTTL after login, never past the
// WithAbsoluteTimeout cap. The store is written at most once per tenth of d.
func WithIdleTimeout(d time.Duration) CookieOption { return func(c *SessionCookie) { c.idle = d } }

// WithAbsoluteTimeout caps a session at d after Session.AuthTime, however
// active it is, so a clinical or financial app forces a fresh login.
func WithAbsoluteTimeout(d time.Duration) CookieOption {
	return func(c *SessionCookie) { c.absolute = d }
}

// WithOnSessionRevoked calls fn with the id of every session that Logout,
// Login (replacing the request's session), or RevokeUser ends, so Live
// sessions bound with BindingKey can be closed (live.Handler.EvictBinding).
// A session that simply expires is not reported. fn must not block.
func WithOnSessionRevoked(fn func(bindingKey string)) CookieOption {
	return func(c *SessionCookie) { c.onRevoked = fn }
}

// WithCookieDomain sets the Domain attribute of the session cookie, such as
// ".platform.com" to share a session across its subdomains. The default is
// host-only.
func WithCookieDomain(domain string) CookieOption {
	return func(c *SessionCookie) { c.domain = func(*http.Request) string { return domain } }
}

// WithCookieDomainFunc sets the Domain attribute of the session cookie per
// request: fn might return ".platform.com" on a platform subdomain and "",
// host-only, on a tenant's custom domain. Logout clears the cookie with the
// same Domain.
func WithCookieDomainFunc(fn func(*http.Request) string) CookieOption {
	return func(c *SessionCookie) { c.domain = fn }
}

// SessionCookie authenticates requests with an HMAC-SHA256 signed cookie that
// carries a session id; the session itself lives in a SessionStore. It
// implements Authenticator.
type SessionCookie struct {
	store  SessionStore
	secret []byte
	name   string
	path   string
	domain func(*http.Request) string
	secure bool
	ttl    time.Duration
	now    func() time.Time

	idle      time.Duration
	absolute  time.Duration
	onRevoked func(string)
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

func (c *SessionCookie) cookie(r *http.Request, value string, expires time.Time, maxAge int) *http.Cookie {
	domain := ""
	if c.domain != nil {
		domain = c.domain(r)
	}
	return &http.Cookie{
		Name: c.name, Value: value, Path: c.path, Domain: domain, Expires: expires, MaxAge: maxAge,
		HttpOnly: true, Secure: c.secure, SameSite: http.SameSiteLaxMode,
	}
}

// Login creates a session for subject, stores it, and sets the cookie on w.
// The session the request's cookie names, if any, is deleted: a login never
// leaves an earlier session usable by whoever else holds its cookie.
func (c *SessionCookie) Login(w http.ResponseWriter, r *http.Request, subject string, data map[string]string) error {
	return c.LoginSession(w, r, Session{Subject: subject, Data: data})
}

// LoginSession is Login for a session with AuthTime and AMR, such as one
// from an OIDC login. ID and ExpiresAt are set here; a zero AuthTime is now.
// CreatedAt, IP, and UserAgent default to now and the request's
// (see ClientIP).
func (c *SessionCookie) LoginSession(w http.ResponseWriter, r *http.Request, sess Session) error {
	if id, ok := c.requestSessionID(r); ok {
		if err := c.end(r.Context(), id); err != nil {
			return err
		}
	}
	return c.issue(w, r, sess)
}

func (c *SessionCookie) requestSessionID(r *http.Request) (string, bool) {
	ck, err := r.Cookie(c.name)
	if err != nil {
		return "", false
	}
	return c.unsign(ck.Value)
}

// end deletes session id and, when it is an impersonation, the
// impersonator's session it keeps, and reports both as revoked.
func (c *SessionCookie) end(ctx context.Context, id string) error {
	sess, err := c.store.Load(ctx, id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	if err := c.store.Delete(ctx, id); err != nil {
		return err
	}
	c.revoked(id)
	if sess.ImpersonatorSessionID != "" {
		if err := c.store.Delete(ctx, sess.ImpersonatorSessionID); err != nil {
			return err
		}
		c.revoked(sess.ImpersonatorSessionID)
	}
	return nil
}

// issue stores sess under a new id and sets its cookie on w.
func (c *SessionCookie) issue(w http.ResponseWriter, r *http.Request, sess Session) error {
	sess, err := c.saveNew(r, sess, time.Time{})
	if err != nil {
		return err
	}
	c.setCookie(w, r, sess)
	return nil
}

// saveNew stores sess under a new id, its expiry capped at limit when limit
// is not zero, and returns the stored session.
func (c *SessionCookie) saveNew(r *http.Request, sess Session, limit time.Time) (Session, error) {
	id, err := NewSessionID()
	if err != nil {
		return Session{}, err
	}
	now := c.now()
	if sess.AuthTime.IsZero() {
		sess.AuthTime = now
	}
	if sess.CreatedAt.IsZero() {
		sess.CreatedAt = now
	}
	sess.LastSeenAt = now
	if sess.IP == "" {
		sess.IP = ClientIP(r)
	}
	if sess.UserAgent == "" {
		sess.UserAgent = userAgent(r)
	}
	sess.ID = id
	sess.ExpiresAt = c.expiry(sess, now)
	if !limit.IsZero() && limit.Before(sess.ExpiresAt) {
		sess.ExpiresAt = limit
	}
	if err := c.store.Save(r.Context(), sess); err != nil {
		return Session{}, err
	}
	return sess, nil
}

// setCookie sets the cookie of sess, which saveNew just stored.
func (c *SessionCookie) setCookie(w http.ResponseWriter, r *http.Request, sess Session) {
	now := sess.LastSeenAt
	cookieExp := now.Add(c.ttl)
	if limit, ok := c.absoluteExpiry(sess); ok && limit.Before(cookieExp) {
		cookieExp = limit
	}
	if sess.ExpiresAt.After(cookieExp) {
		cookieExp = sess.ExpiresAt
	}
	http.SetCookie(w, c.cookie(r, c.sign(sess.ID), cookieExp, int(cookieExp.Sub(now)/time.Second)))
}

// ClientIP returns the host part of r.RemoteAddr: the client address once
// router.TrustedProxies has rewritten it behind a proxy.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

const maxUserAgent = 512

func userAgent(r *http.Request) string {
	ua := r.UserAgent()
	if len(ua) > maxUserAgent {
		ua = strings.ToValidUTF8(ua[:maxUserAgent], "")
	}
	return ua
}

// absoluteExpiry is the absolute expiry of sess, when WithAbsoluteTimeout is set.
func (c *SessionCookie) absoluteExpiry(sess Session) (time.Time, bool) {
	if c.absolute <= 0 || sess.AuthTime.IsZero() {
		return time.Time{}, false
	}
	return sess.AuthTime.Add(c.absolute), true
}

// expiry is when sess should expire if it is used at now.
func (c *SessionCookie) expiry(sess Session, now time.Time) time.Time {
	exp := now.Add(c.ttl)
	if c.idle > 0 {
		exp = now.Add(c.idle)
	}
	if limit, ok := c.absoluteExpiry(sess); ok && limit.Before(exp) {
		exp = limit
	}
	return exp
}

func (c *SessionCookie) revoked(id string) {
	if c.onRevoked != nil {
		c.onRevoked(id)
	}
}

// Logout deletes the request's session and clears the cookie. Logging out
// of an impersonation also ends the impersonator's session.
func (c *SessionCookie) Logout(w http.ResponseWriter, r *http.Request) error {
	if id, ok := c.requestSessionID(r); ok {
		if err := c.end(r.Context(), id); err != nil {
			return err
		}
	}
	http.SetCookie(w, c.cookie(r, "", time.Unix(0, 0), -1))
	return nil
}

// RevokeUser deletes every session of userID, such as after a password
// change or an admin lock, and reports each one to WithOnSessionRevoked. The
// store must implement UserSessionStore.
func (c *SessionCookie) RevokeUser(ctx context.Context, userID string) error {
	us, ok := c.store.(UserSessionStore)
	if !ok {
		return errors.New("auth: RevokeUser needs a UserSessionStore")
	}
	sessions, err := us.ListByUser(ctx, userID)
	if err != nil {
		return err
	}
	if err := us.DeleteByUser(ctx, userID); err != nil {
		return err
	}
	for _, s := range sessions {
		c.revoked(s.ID)
	}
	return nil
}

// BindingKey returns the id of the request's session, or "" without a valid
// cookie. Use it with live.WithSessionBinding: it is the key
// WithOnSessionRevoked reports.
func (c *SessionCookie) BindingKey(r *http.Request) string {
	ck, err := r.Cookie(c.name)
	if err != nil {
		return ""
	}
	id, _ := c.unsign(ck.Value)
	return id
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
	now := c.now()
	if limit, ok := c.absoluteExpiry(sess); ok && !now.Before(limit) {
		if err := c.store.Delete(r.Context(), id); err != nil {
			return Session{}, err
		}
		c.revoked(id)
		return Session{}, ErrUnauthenticated
	}
	var parked Session
	if sess.ImpersonatorID != "" {
		parked, err = c.impersonatorSession(r.Context(), sess)
		if errors.Is(err, ErrNotFound) {
			if err := c.store.Delete(r.Context(), id); err != nil {
				return Session{}, err
			}
			c.revoked(id)
			return Session{}, ErrUnauthenticated
		}
		if err != nil {
			return Session{}, err
		}
	}
	if err := c.refresh(r, &sess, parked, now); errors.Is(err, ErrNotFound) {
		return Session{}, ErrUnauthenticated
	} else if err != nil {
		return Session{}, err
	}
	return sess, nil
}

// lastSeenInterval is how stale Session.LastSeenAt may get before an
// authenticated request writes it.
const lastSeenInterval = time.Minute

// refresh slides the expiry of sess, and of parked, the impersonator's
// session behind it, when WithIdleTimeout is due, and records LastSeenAt
// and a changed IP on a SessionManager.
func (c *SessionCookie) refresh(r *http.Request, sess *Session, parked Session, now time.Time) error {
	ctx := r.Context()
	var exp time.Time
	if c.idle > 0 {
		if next := c.expiry(*sess, now); next.Sub(sess.ExpiresAt) >= c.idle/10 {
			exp = next
		}
	}
	ip := ClientIP(r)
	sm, managed := c.store.(SessionManager)
	seenDue := now.Sub(sess.LastSeenAt) >= lastSeenInterval || ip != "" && ip != sess.IP
	switch {
	case managed && (seenDue || !exp.IsZero()):
		if err := sm.TouchActivity(ctx, sess.ID, SessionActivity{LastSeenAt: now, IP: ip, ExpiresAt: exp}); err != nil {
			return err
		}
		sess.LastSeenAt = now
		if ip != "" {
			sess.IP = ip
		}
	case !exp.IsZero():
		next := *sess
		next.ExpiresAt = exp
		if err := c.slide(ctx, next); err != nil {
			return err
		}
	}
	if exp.IsZero() {
		return nil
	}
	sess.ExpiresAt = exp
	if parked.ID != "" {
		parked.ExpiresAt = c.expiry(parked, now)
		return c.slide(ctx, parked)
	}
	return nil
}

// slide stores the new expiry of sess. A plain Save would write the whole
// session back, recreating it if a concurrent Logout deleted it after Load.
func (c *SessionCookie) slide(ctx context.Context, sess Session) error {
	if t, ok := c.store.(SessionToucher); ok {
		return t.Touch(ctx, sess.ID, sess.ExpiresAt)
	}
	return c.store.Save(ctx, sess)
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
	d := Description{Provider: "auth.sessioncookie", Settings: map[string]string{
		"cookie":    c.name,
		"secure":    strconv.FormatBool(c.secure),
		"same_site": "Lax",
		"http_only": "true",
		"signing":   "hmac-sha256",
		"secret":    Redacted,
		"store":     c.store.Describe().Provider,
	}}
	if c.idle > 0 {
		d.Settings["idle_timeout"] = c.idle.String()
	}
	if c.absolute > 0 {
		d.Settings["absolute_timeout"] = c.absolute.String()
	}
	return d
}
