// Package auth is Fletch's authentication toolkit: session stores, signed
// session cookies, argon2id password hashing, cross-origin protection, and
// request-context helpers. Its only dependency outside the standard library
// is golang.org/x/crypto/argon2, which is pure Go.
package auth

import (
	"context"
	"errors"
	"net/http"
)

var (
	// ErrNotFound is returned by a SessionStore for an unknown or expired id.
	ErrNotFound = errors.New("auth: not found")
	// ErrUnauthenticated means the request carries no valid credentials.
	ErrUnauthenticated = errors.New("auth: unauthenticated")
	// ErrForbidden means the caller is known but not allowed.
	ErrForbidden = errors.New("auth: forbidden")
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// Description is what an auth component reports about itself for
// `fletch ax inspect`. Settings are already redacted.
type Description struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Authenticator identifies the caller of a request.
type Authenticator interface {
	// Authenticate returns the subject of the request, or ErrUnauthenticated.
	Authenticate(r *http.Request) (string, error)
	// Describe reports the provider for AX inspection.
	Describe() Description
}

type noAuth struct{}

// NoAuth returns an Authenticator that accepts every request with an empty
// subject, for apps and tests that have no users.
func NoAuth() Authenticator { return noAuth{} }

func (noAuth) Authenticate(*http.Request) (string, error) { return "", nil }
func (noAuth) Describe() Description                      { return Description{Provider: "auth.noauth"} }

type userKey struct{}

// WithUser returns a context that carries the authenticated subject.
func WithUser(ctx context.Context, subject string) context.Context {
	return context.WithValue(ctx, userKey{}, subject)
}

// User returns the subject stored by WithUser.
func User(ctx context.Context) (string, bool) {
	s, ok := ctx.Value(userKey{}).(string)
	return s, ok
}

// SessionAuthenticator is an Authenticator that can return the whole
// session; SessionCookie is one. SessionMiddleware uses it to make the
// session available through SessionFromContext without a second load.
type SessionAuthenticator interface {
	Authenticator
	AuthenticateSession(r *http.Request) (Session, error)
}

type sessionKey struct{}

// WithSession returns a context that carries the authenticated session.
func WithSession(ctx context.Context, s Session) context.Context {
	return context.WithValue(ctx, sessionKey{}, s)
}

// SessionFromContext returns the session stored by WithSession.
func SessionFromContext(ctx context.Context) (Session, bool) {
	s, ok := ctx.Value(sessionKey{}).(Session)
	return s, ok
}

type impersonatorKey struct{}

// WithImpersonator returns a context that records that the request's user
// is being impersonated by impersonatorID. SessionMiddleware sets it from
// Session.ImpersonatorID.
func WithImpersonator(ctx context.Context, impersonatorID string) context.Context {
	return context.WithValue(ctx, impersonatorKey{}, impersonatorID)
}

// Impersonator returns the real user behind an impersonated request: the
// value WithImpersonator stored. User is the impersonated user.
func Impersonator(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(impersonatorKey{}).(string)
	return id, ok && id != ""
}

// IsImpersonating reports whether ctx carries an impersonator.
func IsImpersonating(ctx context.Context) bool {
	_, ok := Impersonator(ctx)
	return ok
}
