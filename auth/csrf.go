package auth

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

// DefaultCSRFField is the form field CSRF reads the token from.
const DefaultCSRFField = "_csrf"

// DefaultCSRFHeader is the request header CSRF reads the token from. It is
// checked before the form field, and a request that sends it has its body
// left unread.
const DefaultCSRFHeader = "X-CSRF-Token"

// DefaultCSRFMaxBodyBytes is the largest form body CSRF parses to find the
// token field, the same as the router's default form limit.
const DefaultCSRFMaxBodyBytes = 1 << 20

const csrfMultipartMemory = 32 << 20

// ErrCSRF is the reason an unsafe request was rejected.
var ErrCSRF = errors.New("auth: invalid csrf token")

type csrfKey struct{}

// CSRFToken returns the token CSRF made available to the request, or "".
func CSRFToken(ctx context.Context) string {
	s, _ := ctx.Value(csrfKey{}).(string)
	return s
}

// CSRFTokenFromRequest is CSRFToken(r.Context()).
func CSRFTokenFromRequest(r *http.Request) string { return CSRFToken(r.Context()) }

// WithCSRFToken returns a context that carries token.
func WithCSRFToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, csrfKey{}, token)
}

type csrfConfig struct {
	cookie   string
	maxBody  int64
	field    string
	header   string
	path     string
	secure   bool
	onError  http.Handler
	onToken  []func(context.Context, string) context.Context
	sameSite http.SameSite
}

// CSRFOption configures CSRF.
type CSRFOption func(*csrfConfig)

// WithCSRFCookie sets the cookie name. The default is "fletch_csrf".
func WithCSRFCookie(name string) CSRFOption { return func(c *csrfConfig) { c.cookie = name } }

// WithCSRFField sets the form field. The default is "_csrf".
func WithCSRFField(name string) CSRFOption { return func(c *csrfConfig) { c.field = name } }

// WithCSRFHeader sets the request header. The default is "X-CSRF-Token".
func WithCSRFHeader(name string) CSRFOption { return func(c *csrfConfig) { c.header = name } }

// WithCSRFMaxBodyBytes sets the largest urlencoded or multipart body CSRF
// reads when the token comes in the form field; a larger body is answered
// 413. The default is DefaultCSRFMaxBodyBytes. A urlencoded body is read,
// checked, and handed on unparsed, so the route still applies its own form
// limit. A multipart form is parsed here and is what the handler sees, so
// for multipart this limit replaces the route's: raise it, or send the token
// in the header, for larger uploads.
func WithCSRFMaxBodyBytes(n int64) CSRFOption {
	return func(c *csrfConfig) {
		if n > 0 {
			c.maxBody = n
		}
	}
}

// WithCSRFSecure sets the Secure attribute of the cookie. It defaults to
// true; turn it off only for plain-HTTP local development.
func WithCSRFSecure(secure bool) CSRFOption { return func(c *csrfConfig) { c.secure = secure } }

// WithCSRFPath sets the cookie path. The default is "/".
func WithCSRFPath(p string) CSRFOption { return func(c *csrfConfig) { c.path = p } }

// WithCSRFErrorHandler answers rejected requests instead of the default
// 403. CSRFError(r) reports why.
func WithCSRFErrorHandler(h http.Handler) CSRFOption {
	return func(c *csrfConfig) {
		if h != nil {
			c.onError = h
		}
	}
}

// WithCSRFContext lets a caller copy the token into its own context key on
// every request. It may be given more than once; the hooks run in order.
func WithCSRFContext(fn func(ctx context.Context, token string) context.Context) CSRFOption {
	return func(c *csrfConfig) {
		if fn != nil {
			c.onToken = append(c.onToken, fn)
		}
	}
}

type csrfErrKey struct{}

// CSRFError returns why CSRF rejected the request; it is meant for a custom
// error handler.
func CSRFError(r *http.Request) error {
	err, _ := r.Context().Value(csrfErrKey{}).(error)
	return err
}

// CSRF returns middleware that protects unsafe requests with a signed
// double-submit token. The cookie holds "<token>.<hmac(token)>"; forms and
// scripts echo the token in the field or header. The signature stops a
// planted cookie from being accepted, the constant-time comparison stops
// timing leaks. It complements OriginProtection; use both. secret must be at
// least MinSecretLen bytes.
func CSRF(secret []byte, opts ...CSRFOption) (func(http.Handler) http.Handler, error) {
	if len(secret) < MinSecretLen {
		return nil, errors.New("auth: csrf secret must be at least 32 bytes")
	}
	secret = append([]byte(nil), secret...)
	c := csrfConfig{
		cookie: "fletch_csrf", field: DefaultCSRFField, header: DefaultCSRFHeader,
		path: "/", secure: true, sameSite: http.SameSiteLaxMode,
		maxBody: DefaultCSRFMaxBodyBytes,
	}
	for _, o := range opts {
		o(&c)
	}
	if c.onError == nil {
		c.onError = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "forbidden", http.StatusForbidden)
		})
	}
	sign := func(tok string) string {
		mac := hmac.New(sha256.New, secret)
		mac.Write([]byte(tok))
		return tok + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	}
	fromCookie := func(r *http.Request) (string, bool) {
		ck, err := r.Cookie(c.cookie)
		if err != nil {
			return "", false
		}
		i := strings.LastIndexByte(ck.Value, '.')
		if i <= 0 {
			return "", false
		}
		tok := ck.Value[:i]
		if subtle.ConstantTimeCompare([]byte(sign(tok)), []byte(ck.Value)) != 1 {
			return "", false
		}
		return tok, true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			tok, ok := fromCookie(r)
			if !ok {
				var b [32]byte
				if _, err := rand.Read(b[:]); err != nil {
					http.Error(w, "internal error", http.StatusInternalServerError)
					return
				}
				tok = base64.RawURLEncoding.EncodeToString(b[:])
				http.SetCookie(w, &http.Cookie{
					Name: c.cookie, Value: sign(tok), Path: c.path,
					HttpOnly: true, Secure: c.secure, SameSite: c.sameSite,
				})
			}
			ctx := WithCSRFToken(r.Context(), tok)
			for _, fn := range c.onToken {
				ctx = fn(ctx, tok)
			}
			r = r.WithContext(ctx)
			switch r.Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
			default:
				got := r.Header.Get(c.header)
				if got == "" && ok {
					var status int
					got, status = c.formToken(w, r)
					if status != 0 {
						http.Error(w, http.StatusText(status), status)
						return
					}
				}
				if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
					r = r.WithContext(context.WithValue(r.Context(), csrfErrKey{}, ErrCSRF))
					c.onError.ServeHTTP(w, r)
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}, nil
}

// formToken reads the token field from a urlencoded or multipart body of at
// most c.maxBody bytes. It answers a status when the body is too large or
// malformed, and "" for any other content type. A urlencoded body is put
// back unparsed so the next handler parses it under its own limit.
func (c *csrfConfig) formToken(w http.ResponseWriter, r *http.Request) (string, int) {
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if ct != "application/x-www-form-urlencoded" && ct != "multipart/form-data" {
		return "", 0
	}
	if r.Body == nil || r.Body == http.NoBody {
		return "", 0
	}
	if ct == "multipart/form-data" {
		r.Body = http.MaxBytesReader(w, r.Body, c.maxBody)
		err := r.ParseMultipartForm(min(c.maxBody, csrfMultipartMemory))
		if err == nil {
			_, err = io.Copy(io.Discard, r.Body)
		}
		if err != nil {
			return "", formStatus(err)
		}
		return r.PostForm.Get(c.field), 0
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, c.maxBody))
	if err != nil {
		return "", formStatus(err)
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	form, err := url.ParseQuery(string(raw))
	if err != nil {
		return "", http.StatusBadRequest
	}
	return form.Get(c.field), 0
}

func formStatus(err error) int {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}
