package oauth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fletchhq/fletch/auth"
)

// ErrFlow means the login-flow cookie or state did not match.
var ErrFlow = errors.New("oauth: invalid login flow")

// User is the session user a MapProfileFunc returns.
type User struct {
	Subject string
	Data    map[string]string
}

// MapProfileFunc turns a provider profile into a session user. Return an
// error wrapping auth.ErrForbidden to refuse the sign-in, for example for
// an unverified email.
type MapProfileFunc func(ctx context.Context, p Profile) (User, error)

// LoginOption configures NewLogin.
type LoginOption func(*loginConfig)

type loginConfig struct {
	mapper       MapProfileFunc
	cookieOpts   []auth.CookieOption
	secure       bool
	flowCookie   string
	flowTTL      time.Duration
	postLogout   string
	errorHandler func(http.ResponseWriter, *http.Request, error)
}

// MapProfile sets how profiles become session users. The default subject is
// "<provider>:<provider subject>" with email and name in the session data.
func MapProfile(m MapProfileFunc) LoginOption { return func(c *loginConfig) { c.mapper = m } }

// SessionCookieOptions configures the session cookie.
func SessionCookieOptions(o ...auth.CookieOption) LoginOption {
	return func(c *loginConfig) { c.cookieOpts = append(c.cookieOpts, o...) }
}

// Secure sets the Secure attribute on both cookies. Default true; turn it off
// only for plain-HTTP local development.
func Secure(b bool) LoginOption { return func(c *loginConfig) { c.secure = b } }

// PostLogoutURL sets where LogoutHandler redirects. Default "/".
func PostLogoutURL(u string) LoginOption { return func(c *loginConfig) { c.postLogout = u } }

// ErrorHandler replaces the default plain-text error responses.
func ErrorHandler(h func(http.ResponseWriter, *http.Request, error)) LoginOption {
	return func(c *loginConfig) { c.errorHandler = h }
}

// Login wires a Client to browser sessions: a login redirect, a callback
// that checks state and PKCE and starts a session, and a logout. It
// implements auth.Authenticator.
type Login struct {
	client  *Client
	cfg     loginConfig
	cookie  *auth.SessionCookie
	flowKey []byte
}

var _ auth.Authenticator = (*Login)(nil)

func derive(secret []byte, purpose string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("fletch/auth/oauth/" + purpose))
	return m.Sum(nil)
}

// NewLogin returns a Login. secret signs the session and flow cookies and
// must be at least auth.MinSecretLen bytes.
func NewLogin(c *Client, store auth.SessionStore, secret []byte, opts ...LoginOption) (*Login, error) {
	cfg := loginConfig{secure: true, flowCookie: "fletch_oauth_flow", flowTTL: 10 * time.Minute, postLogout: "/"}
	for _, o := range opts {
		o(&cfg)
	}
	if store == nil {
		return nil, errors.New("oauth: session store is required")
	}
	if len(secret) < auth.MinSecretLen {
		return nil, fmt.Errorf("oauth: secret must be at least %d bytes", auth.MinSecretLen)
	}
	if !safeLocalPath(cfg.postLogout) {
		return nil, errors.New("oauth: post-logout url must be a local path")
	}
	if cfg.mapper == nil {
		cfg.mapper = defaultMapper
	}
	cookieOpts := append([]auth.CookieOption{auth.WithSecure(cfg.secure), auth.WithCookieClock(c.cfg.Now)}, cfg.cookieOpts...)
	sc, err := auth.NewSessionCookie(store, derive(secret, "session"), cookieOpts...)
	if err != nil {
		return nil, err
	}
	return &Login{client: c, cfg: cfg, cookie: sc, flowKey: derive(secret, "flow")}, nil
}

func defaultMapper(_ context.Context, p Profile) (User, error) {
	data := map[string]string{"provider": p.Provider}
	if p.Email != "" {
		data["email"] = p.Email
		if p.EmailVerified {
			data["email_verified"] = "true"
		}
	}
	if p.Name != "" {
		data["name"] = p.Name
	}
	return User{Subject: p.Provider + ":" + p.Subject, Data: data}, nil
}

// Authenticate returns the subject of the request's session.
func (l *Login) Authenticate(r *http.Request) (string, error) { return l.cookie.Authenticate(r) }

// Describe reports the provider for AX inspection. Secrets are redacted.
func (l *Login) Describe() auth.Description {
	s := map[string]string{
		"provider":      l.client.cfg.Name,
		"client_id":     l.client.cfg.ClientID,
		"client_secret": "none",
		"redirect_url":  l.client.cfg.RedirectURL,
		"scopes":        strings.Join(l.client.scopes(), " "),
		"flow":          "authorization_code",
		"pkce":          "S256",
		"signing_key":   auth.Redacted,
	}
	if l.client.cfg.ClientSecret != "" || l.client.cfg.ClientSecretFunc != nil {
		s["client_secret"] = auth.Redacted
	}
	return auth.Description{Provider: "auth.oauth", Settings: s}
}

type flowState struct {
	State    string `json:"s"`
	Verifier string `json:"v"`
	ReturnTo string `json:"r"`
	Expires  int64  `json:"e"`
	Nonce    string `json:"n,omitempty"`
	// Provider, Intent and UserID are set by Registry flows.
	Provider string `json:"p,omitempty"`
	Intent   string `json:"i,omitempty"`
	UserID   string `json:"u,omitempty"`
}

func (l *Login) mac(payload string) string {
	m := hmac.New(sha256.New, l.flowKey)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (l *Login) flowCookie(value string, maxAge int) *http.Cookie {
	c := &http.Cookie{Name: l.cfg.flowCookie, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: l.cfg.secure, SameSite: flowSameSite(l.client, l.cfg.secure)}
	if maxAge < 0 {
		c.Expires = time.Unix(0, 0)
	}
	return c
}

func (l *Login) decodeFlow(r *http.Request) (flowState, error) {
	ck, err := r.Cookie(l.cfg.flowCookie)
	if err != nil {
		return flowState{}, fmt.Errorf("%w: missing flow cookie", ErrFlow)
	}
	payload, mac, ok := strings.Cut(ck.Value, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(l.mac(payload))) {
		return flowState{}, fmt.Errorf("%w: bad flow cookie signature", ErrFlow)
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	var f flowState
	if err != nil || json.Unmarshal(b, &f) != nil {
		return flowState{}, fmt.Errorf("%w: flow cookie payload", ErrFlow)
	}
	if !l.client.cfg.Now().Before(time.Unix(f.Expires, 0)) {
		return flowState{}, fmt.Errorf("%w: flow expired", ErrFlow)
	}
	return f, nil
}

// flowSameSite is Lax, except for form_post providers, whose callback is a
// cross-site POST that browsers only send SameSite=None cookies on (which
// needs Secure).
func flowSameSite(c *Client, secure bool) http.SameSite {
	if c.formPost() && secure {
		return http.SameSiteNoneMode
	}
	return http.SameSiteLaxMode
}

// callbackParams returns the callback parameters: the query for a GET
// callback, the form body for a form_post POST. Only the method that matches
// the provider's response mode is accepted, so a form_post provider's code
// cannot arrive in a URL.
func callbackParams(w http.ResponseWriter, r *http.Request, formPost bool) (url.Values, bool) {
	want := http.MethodGet
	if formPost {
		want = http.MethodPost
	}
	if r.Method != want {
		w.Header().Set("Allow", want)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return nil, false
	}
	if !formPost {
		return r.URL.Query(), true
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		return url.Values{}, true
	}
	return r.PostForm, true
}

func safeLocalPath(s string) bool {
	if s == "" || s[0] != '/' || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n\t") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "" && u.Host == ""
}

// LoginHandler starts the flow: it keeps state, the PKCE verifier and a local
// ?return_to= path in a signed short-lived cookie and redirects to the
// provider.
func (l *Login) LoginHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state, err := randomToken()
		if err != nil {
			l.fail(w, r, err)
			return
		}
		verifier, err := NewVerifier()
		if err != nil {
			l.fail(w, r, err)
			return
		}
		f := flowState{State: state, Verifier: verifier, ReturnTo: "/", Expires: l.client.cfg.Now().Add(l.cfg.flowTTL).Unix()}
		var extra url.Values
		if l.client.cfg.IDTokenProfile != nil {
			if f.Nonce, err = randomToken(); err != nil {
				l.fail(w, r, err)
				return
			}
			extra = url.Values{"nonce": {f.Nonce}}
		}
		if rt := r.URL.Query().Get("return_to"); safeLocalPath(rt) {
			f.ReturnTo = rt
		}
		b, err := json.Marshal(f)
		if err != nil {
			l.fail(w, r, err)
			return
		}
		payload := base64.RawURLEncoding.EncodeToString(b)
		http.SetCookie(w, l.flowCookie(payload+"."+l.mac(payload), int(l.cfg.flowTTL/time.Second)))
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, l.client.AuthCodeURLWith(state, verifier, extra), http.StatusSeeOther)
	})
}

// CallbackHandler finishes the flow: it checks the flow cookie and state,
// exchanges the code with the PKCE verifier, loads the profile, and starts a
// session. The flow cookie is cleared whatever the outcome, so a callback URL
// cannot be replayed.
func (l *Login) CallbackHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q, ok := callbackParams(w, r, l.client.formPost())
		if !ok {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		f, err := l.decodeFlow(r)
		http.SetCookie(w, l.flowCookie("", -1))
		if err != nil {
			l.fail(w, r, err)
			return
		}
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
			l.fail(w, r, fmt.Errorf("%w: state mismatch", ErrFlow))
			return
		}
		if e := q.Get("error"); e != "" {
			l.fail(w, r, fmt.Errorf("%w: provider returned error %q", auth.ErrForbidden, e))
			return
		}
		code := q.Get("code")
		if code == "" {
			l.fail(w, r, fmt.Errorf("%w: missing code", ErrFlow))
			return
		}
		tok, err := l.client.Exchange(r.Context(), code, f.Verifier)
		if err != nil {
			l.fail(w, r, err)
			return
		}
		p, err := l.client.FetchProfileWithNonce(r.Context(), tok, f.Nonce)
		if err != nil {
			l.fail(w, r, err)
			return
		}
		p = l.client.Augment(p, q)
		u, err := l.cfg.mapper(r.Context(), p)
		if err != nil {
			l.fail(w, r, err)
			return
		}
		if u.Subject == "" {
			l.fail(w, r, fmt.Errorf("%w: mapper returned an empty subject", auth.ErrForbidden))
			return
		}
		if err := l.cookie.Login(w, r, u.Subject, u.Data); err != nil {
			l.fail(w, r, err)
			return
		}
		http.Redirect(w, r, f.ReturnTo, http.StatusSeeOther)
	})
}

// LogoutHandler deletes the session and redirects. It accepts only POST so a
// cross-site link cannot sign a user out; pair it with auth.OriginProtection.
func (l *Login) LogoutHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := l.cookie.Logout(w, r); err != nil {
			l.fail(w, r, err)
			return
		}
		http.Redirect(w, r, l.cfg.postLogout, http.StatusSeeOther)
	})
}

func (l *Login) fail(w http.ResponseWriter, r *http.Request, err error) {
	if l.cfg.errorHandler != nil {
		l.cfg.errorHandler(w, r, err)
		return
	}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrFlow), errors.Is(err, ErrIDToken):
		status = http.StatusBadRequest
	case errors.Is(err, auth.ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, ErrExchange), errors.Is(err, ErrProfile), errors.Is(err, ErrProvider):
		status = http.StatusBadGateway
	}
	http.Error(w, http.StatusText(status), status)
}
