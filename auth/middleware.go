package auth

import (
	"errors"
	"fmt"
	"net/http"
)

// SessionMiddleware authenticates each request with a and, on success, puts
// the subject in the request context (see User). Unauthenticated requests
// pass through without a user; wrap handlers that need one in RequireUser.
// Any other authentication error is a 500.
func SessionMiddleware(a Authenticator) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var (
				subject string
				sess    Session
				err     error
			)
			sa, withSession := a.(SessionAuthenticator)
			if withSession {
				sess, err = sa.AuthenticateSession(r)
				subject = sess.Subject
			} else {
				subject, err = a.Authenticate(r)
			}
			switch {
			case err == nil:
				ctx := WithUser(r.Context(), subject)
				if withSession {
					ctx = WithSession(ctx, sess)
					if sess.ImpersonatorID != "" {
						ctx = WithImpersonator(ctx, sess.ImpersonatorID)
					}
				}
				r = r.WithContext(ctx)
			case errors.Is(err, ErrUnauthenticated):
			default:
				http.Error(w, "internal error", http.StatusInternalServerError)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// RequireUser answers 401 unless SessionMiddleware found a user.
func RequireUser(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := User(r.Context()); !ok {
			http.Error(w, "unauthenticated", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// OriginProtection rejects cross-origin state-changing requests using
// http.CrossOriginProtection. trusted lists extra origins such as
// "https://app.example.com" that may submit cross-origin.
func OriginProtection(trusted ...string) (func(http.Handler) http.Handler, error) {
	cop := http.NewCrossOriginProtection()
	for _, o := range trusted {
		if err := cop.AddTrustedOrigin(o); err != nil {
			return nil, fmt.Errorf("auth: trusted origin %q: %w", o, err)
		}
	}
	return cop.Handler, nil
}

// OriginProtectionFunc is OriginProtection that also asks trust about a
// cross-origin request the static rules reject, such as one from a tenant's
// custom domain. trust sees only requests that carry an Origin header; a
// cross-site request without one is still rejected.
func OriginProtectionFunc(trust func(r *http.Request, origin string) bool, trusted ...string) (func(http.Handler) http.Handler, error) {
	cop := http.NewCrossOriginProtection()
	for _, o := range trusted {
		if err := cop.AddTrustedOrigin(o); err != nil {
			return nil, fmt.Errorf("auth: trusted origin %q: %w", o, err)
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := cop.Check(r); err != nil {
				origin := r.Header.Get("Origin")
				if origin == "" || trust == nil || !trust(r, origin) {
					http.Error(w, err.Error(), http.StatusForbidden)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}
