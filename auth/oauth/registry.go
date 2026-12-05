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
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/auth"
)

const (
	intentLogin = "login"
	intentLink  = "link"
)

var providerName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// LinkFunc stores a provider identity for an already signed-in user. Return
// an error wrapping auth.ErrForbidden to refuse, for example when the
// identity already belongs to another account.
type LinkFunc func(ctx context.Context, userID string, p Profile) error

// UnlinkFunc removes a provider from a signed-in user. It is where the app
// refuses to remove the user's last sign-in method: return an error wrapping
// auth.ErrForbidden.
type UnlinkFunc func(ctx context.Context, userID, provider string) error

type registryConfig struct {
	loginConfig
	basePath    string
	onLink      LinkFunc
	onUnlink    UnlinkFunc
	currentUser func(*http.Request) (string, error)
	csrf        func(*http.Request) error
	reauth      func(*http.Request, string) error
}

// RegistryOption configures NewRegistry.
type RegistryOption func(*registryConfig)

// WithLoginOptions applies LoginOptions (MapProfile, Secure,
// SessionCookieOptions, PostLogoutURL, ErrorHandler) to the registry.
func WithLoginOptions(o ...LoginOption) RegistryOption {
	return func(c *registryConfig) {
		for _, f := range o {
			f(&c.loginConfig)
		}
	}
}

// BasePath sets the URL prefix the registry serves under. Default "/auth".
func BasePath(p string) RegistryOption { return func(c *registryConfig) { c.basePath = p } }

// OnLogin sets how a provider profile becomes the session user. It is
// MapProfile for registries. Default: "<provider>:<subject>" with email and
// name in the session data.
func OnLogin(m MapProfileFunc) RegistryOption { return func(c *registryConfig) { c.mapper = m } }

// OnLink enables /{provider}/link and sets how an identity is stored.
func OnLink(f LinkFunc) RegistryOption { return func(c *registryConfig) { c.onLink = f } }

// OnUnlink enables /{provider}/unlink and sets how an identity is removed.
func OnUnlink(f UnlinkFunc) RegistryOption { return func(c *registryConfig) { c.onUnlink = f } }

// CurrentUser sets how the signed-in user is found for link and unlink.
// Default: the registry's own session cookie. Return an error wrapping
// auth.ErrUnauthenticated when nobody is signed in.
func CurrentUser(f func(r *http.Request) (string, error)) RegistryOption {
	return func(c *registryConfig) { c.currentUser = f }
}

// CheckCSRF replaces the default CSRF check on link and unlink. The default
// accepts a request only when Sec-Fetch-Site is same-origin, or its Origin
// header matches the Host. Any error refuses the request with 403.
func CheckCSRF(f func(r *http.Request) error) RegistryOption {
	return func(c *registryConfig) { c.csrf = f }
}

// RequireReauth adds a step-up check before link and unlink, for example
// "password confirmed in the last five minutes". It receives the signed-in
// user. Any error is answered 403.
func RequireReauth(f func(r *http.Request, userID string) error) RegistryOption {
	return func(c *registryConfig) { c.reauth = f }
}

// OnError replaces the default plain-text error responses.
func OnError(h func(http.ResponseWriter, *http.Request, error)) RegistryOption {
	return func(c *registryConfig) { c.errorHandler = h }
}

// Registry serves several providers under one prefix:
//
//	GET       {base}/{provider}            start sign-in
//	GET|POST  {base}/{provider}/callback   finish sign-in or link (POST for form_post providers)
//	POST      {base}/{provider}/link       start linking for the signed-in user
//	POST      {base}/{provider}/unlink     unlink for the signed-in user
//
// The flow cookie is signed and carries the provider, the intent (login or
// link), the state, the PKCE verifier, the nonce and, for links, the user
// who started it. A callback is honored only for the provider and intent it
// was minted for.
type Registry struct {
	cfg        registryConfig
	cookie     *auth.SessionCookie
	flowKey    []byte
	pendingKey []byte

	mu      sync.RWMutex
	clients map[string]*Client
}

// NewRegistry returns a Registry. secret signs the session and flow cookies
// and must be at least auth.MinSecretLen bytes. Add providers with Add.
func NewRegistry(store auth.SessionStore, secret []byte, opts ...RegistryOption) (*Registry, error) {
	cfg := registryConfig{
		loginConfig: loginConfig{secure: true, flowCookie: "fletch_oauth_registry", flowTTL: 10 * time.Minute, postLogout: "/"},
		basePath:    "/auth",
	}
	for _, o := range opts {
		o(&cfg)
	}
	if store == nil {
		return nil, errors.New("oauth: session store is required")
	}
	if len(secret) < auth.MinSecretLen {
		return nil, fmt.Errorf("oauth: secret must be at least %d bytes", auth.MinSecretLen)
	}
	cfg.basePath = strings.TrimRight(cfg.basePath, "/")
	if !safeLocalPath(cfg.basePath) || strings.ContainsAny(cfg.basePath, "?#") {
		return nil, errors.New("oauth: base path must be a local path")
	}
	if !safeLocalPath(cfg.postLogout) {
		return nil, errors.New("oauth: post-logout URL must be a local path")
	}
	if cfg.mapper == nil {
		cfg.mapper = defaultMapper
	}
	if cfg.csrf == nil {
		cfg.csrf = sameOrigin
	}
	g := &Registry{cfg: cfg, flowKey: derive(secret, "flow"), pendingKey: derive(secret, "oauth-link-complete"), clients: map[string]*Client{}}
	cookieOpts := append([]auth.CookieOption{auth.WithSecure(cfg.secure)}, cfg.cookieOpts...)
	sc, err := auth.NewSessionCookie(store, derive(secret, "session"), cookieOpts...)
	if err != nil {
		return nil, err
	}
	g.cookie = sc
	if cfg.currentUser == nil {
		g.cfg.currentUser = sc.Authenticate
	}
	return g, nil
}

// Add registers a provider under its name. The client's RedirectURL must be
// the registry's callback URL for that name.
func (g *Registry) Add(c *Client) error {
	name := c.Name()
	if !providerName.MatchString(name) {
		return fmt.Errorf("oauth: provider name %q must be 1-32 characters of a-z, 0-9, - and _", name)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, dup := g.clients[name]; dup {
		return fmt.Errorf("oauth: provider %q is already registered", name)
	}
	g.clients[name] = c
	return nil
}

// Authenticate returns the subject of the request's session, so a Registry
// can be an auth.Authenticator.
func (g *Registry) Authenticate(r *http.Request) (string, error) { return g.cookie.Authenticate(r) }

// Describe reports the registered providers for AX inspection.
func (g *Registry) Describe() auth.Description {
	g.mu.RLock()
	names := make([]string, 0, len(g.clients))
	for n := range g.clients {
		names = append(names, n)
	}
	g.mu.RUnlock()
	slices.Sort(names)
	return auth.Description{Provider: "auth.oauth.registry", Settings: map[string]string{
		"base_path":   g.cfg.basePath,
		"providers":   strings.Join(names, ","),
		"link":        fmt.Sprint(g.cfg.onLink != nil),
		"unlink":      fmt.Sprint(g.cfg.onUnlink != nil),
		"signing_key": auth.Redacted,
	}}
}

var _ auth.Authenticator = (*Registry)(nil)

// LogoutHandler deletes the session and redirects. POST only; pair it with
// auth.OriginProtection.
func (g *Registry) LogoutHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := g.cookie.Logout(w, r); err != nil {
			g.fail(w, r, err)
			return
		}
		http.Redirect(w, r, g.cfg.postLogout, http.StatusSeeOther)
	})
}

// Pattern returns the ServeMux pattern the registry serves under.
func (g *Registry) Pattern() string { return g.cfg.basePath + "/" }

// Mount registers the registry on a mux (an *http.ServeMux, or anything with
// Handle) at Pattern.
func (g *Registry) Mount(mux interface {
	Handle(pattern string, h http.Handler)
}) {
	mux.Handle(g.Pattern(), g)
}

func (g *Registry) client(name string) *Client {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.clients[name]
}

// ServeHTTP routes {base}/{provider}[/{action}].
func (g *Registry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, g.cfg.basePath+"/")
	if !ok {
		http.NotFound(w, r)
		return
	}
	name, action, _ := strings.Cut(rest, "/")
	c := g.client(name)
	if c == nil {
		http.NotFound(w, r)
		return
	}
	switch action {
	case "":
		if !allow(w, r, http.MethodGet) {
			return
		}
		g.start(w, r, c, intentLogin, "")
	case "callback":
		g.callback(w, r, c)
	case "link/complete":
		g.linkComplete(w, r, c)
	case "link":
		if g.cfg.onLink == nil {
			http.NotFound(w, r)
			return
		}
		g.link(w, r, c)
	case "unlink":
		if g.cfg.onUnlink == nil {
			http.NotFound(w, r)
			return
		}
		g.unlink(w, r, c)
	default:
		http.NotFound(w, r)
	}
}

func allow(w http.ResponseWriter, r *http.Request, method string) bool {
	if r.Method == method {
		return true
	}
	w.Header().Set("Allow", method)
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

// sameOrigin is the default CSRF check: a browser must say the request is
// same-origin, or send an Origin that matches the Host.
func sameOrigin(r *http.Request) error {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin":
		return nil
	case "":
	default:
		return fmt.Errorf("%w: cross-site request", auth.ErrForbidden)
	}
	if o := r.Header.Get("Origin"); o != "" && o != "null" {
		if u, err := url.Parse(o); err == nil && u.Host != "" && u.Host == r.Host {
			return nil
		}
	}
	return fmt.Errorf("%w: same-origin proof missing", auth.ErrForbidden)
}

// guard runs the checks shared by link and unlink and returns the user.
func (g *Registry) guard(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !allow(w, r, http.MethodPost) {
		return "", false
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := g.cfg.csrf(r); err != nil {
		g.fail(w, r, fmt.Errorf("%w: %v", auth.ErrForbidden, err))
		return "", false
	}
	user, err := g.cfg.currentUser(r)
	if err != nil || user == "" {
		g.fail(w, r, auth.ErrUnauthenticated)
		return "", false
	}
	if g.cfg.reauth != nil {
		if err := g.cfg.reauth(r, user); err != nil {
			g.fail(w, r, fmt.Errorf("%w: reauthentication required", auth.ErrForbidden))
			return "", false
		}
	}
	return user, true
}

func (g *Registry) link(w http.ResponseWriter, r *http.Request, c *Client) {
	user, ok := g.guard(w, r)
	if !ok {
		return
	}
	g.start(w, r, c, intentLink, user)
}

func (g *Registry) unlink(w http.ResponseWriter, r *http.Request, c *Client) {
	user, ok := g.guard(w, r)
	if !ok {
		return
	}
	if err := g.cfg.onUnlink(r.Context(), user, c.Name()); err != nil {
		g.fail(w, r, err)
		return
	}
	http.Redirect(w, r, returnTo(r), http.StatusSeeOther)
}

func returnTo(r *http.Request) string {
	if rt := r.FormValue("return_to"); safeLocalPath(rt) {
		return rt
	}
	return "/"
}

func (g *Registry) mac(payload string) string {
	m := hmac.New(sha256.New, g.flowKey)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (g *Registry) setFlow(w http.ResponseWriter, c *Client, value string, maxAge int) {
	ck := &http.Cookie{Name: g.cfg.flowCookie, Value: value, Path: "/", MaxAge: maxAge, HttpOnly: true, Secure: g.cfg.secure, SameSite: flowSameSite(c, g.cfg.secure)}
	if maxAge < 0 {
		ck.Expires = time.Unix(0, 0)
	}
	http.SetCookie(w, ck)
}

func (g *Registry) decodeFlow(r *http.Request, c *Client) (flowState, error) {
	ck, err := r.Cookie(g.cfg.flowCookie)
	if err != nil {
		return flowState{}, fmt.Errorf("%w: missing flow cookie", ErrFlow)
	}
	payload, mac, ok := strings.Cut(ck.Value, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(g.mac(payload))) {
		return flowState{}, fmt.Errorf("%w: bad flow cookie signature", ErrFlow)
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	var f flowState
	if err != nil || json.Unmarshal(b, &f) != nil {
		return flowState{}, fmt.Errorf("%w: flow cookie payload", ErrFlow)
	}
	if !c.cfg.Now().Before(time.Unix(f.Expires, 0)) {
		return flowState{}, fmt.Errorf("%w: flow expired", ErrFlow)
	}
	return f, nil
}

func (g *Registry) start(w http.ResponseWriter, r *http.Request, c *Client, intent, user string) {
	state, err := randomToken()
	if err != nil {
		g.fail(w, r, err)
		return
	}
	verifier, err := NewVerifier()
	if err != nil {
		g.fail(w, r, err)
		return
	}
	f := flowState{State: state, Verifier: verifier, ReturnTo: returnTo(r), Expires: c.cfg.Now().Add(g.cfg.flowTTL).Unix(), Provider: c.Name(), Intent: intent, UserID: user}
	var extra url.Values
	if c.cfg.IDTokenProfile != nil {
		if f.Nonce, err = randomToken(); err != nil {
			g.fail(w, r, err)
			return
		}
		extra = url.Values{"nonce": {f.Nonce}}
	}
	b, err := json.Marshal(f)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	g.setFlow(w, c, payload+"."+g.mac(payload), int(g.cfg.flowTTL/time.Second))
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, c.AuthCodeURLWith(state, verifier, extra), http.StatusSeeOther)
}

func (g *Registry) callback(w http.ResponseWriter, r *http.Request, c *Client) {
	q, ok := callbackParams(w, r, c.formPost())
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	f, err := g.decodeFlow(r, c)
	g.setFlow(w, c, "", -1)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if f.Provider != c.Name() {
		g.fail(w, r, fmt.Errorf("%w: flow belongs to another provider", ErrFlow))
		return
	}
	if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(f.State)) != 1 {
		g.fail(w, r, fmt.Errorf("%w: state mismatch", ErrFlow))
		return
	}
	if f.Intent != intentLogin && f.Intent != intentLink {
		g.fail(w, r, fmt.Errorf("%w: unknown intent", ErrFlow))
		return
	}
	if f.Intent == intentLink {
		if g.cfg.onLink == nil {
			g.fail(w, r, fmt.Errorf("%w: linking is disabled", ErrFlow))
			return
		}
	}
	if f.Intent == intentLink && r.Method != http.MethodPost {
		cur, err := g.cfg.currentUser(r)
		if err != nil || cur == "" {
			g.fail(w, r, auth.ErrUnauthenticated)
			return
		}
		if cur != f.UserID {
			g.fail(w, r, fmt.Errorf("%w: link was started by another user", ErrFlow))
			return
		}
	}
	if e := q.Get("error"); e != "" {
		g.fail(w, r, fmt.Errorf("%w: provider returned error %q", auth.ErrForbidden, e))
		return
	}
	code := q.Get("code")
	if code == "" {
		g.fail(w, r, fmt.Errorf("%w: missing code", ErrFlow))
		return
	}
	tok, err := c.Exchange(r.Context(), code, f.Verifier)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	p, err := c.FetchProfileWithNonce(r.Context(), tok, f.Nonce)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	p = c.Augment(p, q)
	if f.Intent == intentLink && r.Method == http.MethodPost {
		g.deferLink(w, r, c, f, p)
		return
	}
	if f.Intent == intentLink {
		if err := g.cfg.onLink(r.Context(), f.UserID, p); err != nil {
			g.fail(w, r, err)
			return
		}
		http.Redirect(w, r, f.ReturnTo, http.StatusSeeOther)
		return
	}
	u, err := g.cfg.mapper(r.Context(), p)
	if err != nil {
		g.fail(w, r, err)
		return
	}
	if u.Subject == "" {
		g.fail(w, r, fmt.Errorf("%w: mapper returned an empty subject", auth.ErrForbidden))
		return
	}
	if err := g.cookie.Login(w, r, u.Subject, u.Data); err != nil {
		g.fail(w, r, err)
		return
	}
	http.Redirect(w, r, f.ReturnTo, http.StatusSeeOther)
}

const pendingLinkCookie = "fletch_oauth_link"

type pendingLink struct {
	Provider string  `json:"p"`
	UserID   string  `json:"u"`
	Profile  Profile `json:"f"`
	ReturnTo string  `json:"r"`
	Expires  int64   `json:"e"`
}

func (g *Registry) pendingMAC(payload string) string {
	m := hmac.New(sha256.New, g.pendingKey)
	m.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func (g *Registry) setPending(w http.ResponseWriter, r *http.Request, value string, maxAge int) {
	ck := &http.Cookie{Name: pendingLinkCookie, Value: value, Path: g.cfg.basePath + "/", MaxAge: maxAge, HttpOnly: true, Secure: g.cfg.secure, SameSite: http.SameSiteLaxMode}
	if maxAge < 0 {
		ck.Expires = time.Unix(0, 0)
	}
	http.SetCookie(w, ck)
}

// deferLink finishes a cross-site form_post link on a same-site GET, because
// browsers withhold SameSite=Lax session cookies from cross-site POSTs.
func (g *Registry) deferLink(w http.ResponseWriter, r *http.Request, c *Client, f flowState, p Profile) {
	b, err := json.Marshal(pendingLink{Provider: c.Name(), UserID: f.UserID, Profile: p, ReturnTo: f.ReturnTo, Expires: c.cfg.Now().Add(2 * time.Minute).Unix()})
	if err != nil {
		g.fail(w, r, err)
		return
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	g.setPending(w, r, payload+"."+g.pendingMAC(payload), 120)
	http.Redirect(w, r, g.cfg.basePath+"/"+c.Name()+"/link/complete", http.StatusSeeOther)
}

func (g *Registry) linkComplete(w http.ResponseWriter, r *http.Request, c *Client) {
	if !allow(w, r, http.MethodGet) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	ck, err := r.Cookie(pendingLinkCookie)
	g.setPending(w, r, "", -1)
	if err != nil || g.cfg.onLink == nil {
		g.fail(w, r, fmt.Errorf("%w: no pending link", ErrFlow))
		return
	}
	payload, mac, ok := strings.Cut(ck.Value, ".")
	if !ok || !hmac.Equal([]byte(mac), []byte(g.pendingMAC(payload))) {
		g.fail(w, r, fmt.Errorf("%w: bad pending link signature", ErrFlow))
		return
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	var pl pendingLink
	if err != nil || json.Unmarshal(b, &pl) != nil {
		g.fail(w, r, fmt.Errorf("%w: pending link payload", ErrFlow))
		return
	}
	if !c.cfg.Now().Before(time.Unix(pl.Expires, 0)) {
		g.fail(w, r, fmt.Errorf("%w: pending link expired", ErrFlow))
		return
	}
	if pl.Provider != c.Name() {
		g.fail(w, r, fmt.Errorf("%w: pending link belongs to another provider", ErrFlow))
		return
	}
	cur, err := g.cfg.currentUser(r)
	if err != nil || cur == "" {
		g.fail(w, r, auth.ErrUnauthenticated)
		return
	}
	if cur != pl.UserID {
		g.fail(w, r, fmt.Errorf("%w: link was started by another user", auth.ErrForbidden))
		return
	}
	if err := g.cfg.onLink(r.Context(), cur, pl.Profile); err != nil {
		g.fail(w, r, err)
		return
	}
	http.Redirect(w, r, pl.ReturnTo, http.StatusSeeOther)
}

func (g *Registry) fail(w http.ResponseWriter, r *http.Request, err error) {
	if g.cfg.errorHandler != nil {
		g.cfg.errorHandler(w, r, err)
		return
	}
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrFlow), errors.Is(err, ErrIDToken):
		status = http.StatusBadRequest
	case errors.Is(err, auth.ErrUnauthenticated):
		status = http.StatusUnauthorized
	case errors.Is(err, auth.ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, ErrExchange), errors.Is(err, ErrProfile), errors.Is(err, ErrProvider):
		status = http.StatusBadGateway
	}
	http.Error(w, http.StatusText(status), status)
}
