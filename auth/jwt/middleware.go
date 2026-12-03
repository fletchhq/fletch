package jwt

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

type claimsKey struct{}

// WithClaims returns a context that carries the verified claims.
func WithClaims(ctx context.Context, c Claims) context.Context {
	return context.WithValue(ctx, claimsKey{}, c)
}

// ClaimsFromContext returns the claims Middleware stored.
func ClaimsFromContext(ctx context.Context) (Claims, bool) {
	c, ok := ctx.Value(claimsKey{}).(Claims)
	return c, ok
}

// Subject returns the "sub" of the verified token in ctx.
func Subject(ctx context.Context) (string, bool) {
	c, ok := ClaimsFromContext(ctx)
	return c.Subject, ok && c.Subject != ""
}

// MiddlewareOption configures Middleware.
type MiddlewareOption func(*mwConfig)

type mwConfig struct {
	optional bool
	onError  func(http.ResponseWriter, *http.Request, error)
}

// Optional lets requests without a bearer token through unauthenticated. A
// token that is present but invalid is still rejected.
func Optional() MiddlewareOption { return func(c *mwConfig) { c.optional = true } }

// OnError replaces the default 401 response. err wraps ErrInvalidToken or is
// errMissing for an absent token.
func OnError(f func(http.ResponseWriter, *http.Request, error)) MiddlewareOption {
	return func(c *mwConfig) { c.onError = f }
}

// ErrMissingToken means the request has no bearer token.
var ErrMissingToken = errors.New("jwt: missing bearer token")

// BearerToken returns the token of an "Authorization: Bearer" header.
func BearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		if t := strings.TrimSpace(h[7:]); t != "" {
			return t, true
		}
	}
	return "", false
}

// Middleware verifies the bearer token with v and stores the claims in the
// request context. Failures answer 401 with a WWW-Authenticate header, and
// the reason is not leaked to the client.
func Middleware(v *Verifier, opts ...MiddlewareOption) func(http.Handler) http.Handler {
	var cfg mwConfig
	for _, o := range opts {
		o(&cfg)
	}
	fail := func(w http.ResponseWriter, r *http.Request, err error) {
		if cfg.onError != nil {
			cfg.onError(w, r, err)
			return
		}
		challenge := `Bearer`
		if !errors.Is(err, ErrMissingToken) {
			challenge = `Bearer error="invalid_token"`
		}
		w.Header().Set("WWW-Authenticate", challenge)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok, ok := BearerToken(r)
			if !ok {
				if cfg.optional {
					next.ServeHTTP(w, r)
					return
				}
				fail(w, r, ErrMissingToken)
				return
			}
			c, err := v.Verify(r.Context(), tok)
			if err != nil {
				fail(w, r, err)
				return
			}
			next.ServeHTTP(w, r.WithContext(WithClaims(r.Context(), c)))
		})
	}
}
