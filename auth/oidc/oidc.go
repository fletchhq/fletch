// Package oidc is an OpenID Connect relying party for Fletch: authorization
// code flow with PKCE, ID-token verification against the issuer's JWKS
// (RS256, ES256, and ML-DSA-44/65/87 from "AKP" keys), and server-side sessions through auth.SessionStore.
package oidc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/auth"
)

// User is what a MapUserFunc turns verified claims into. Subject becomes the
// session subject; Data is stored with the session.
type User struct {
	Subject string
	Data    map[string]string
}

// MapUserFunc maps verified ID-token claims to a session user. Returning an
// error wrapping auth.ErrForbidden rejects the sign-in with 403.
type MapUserFunc func(ctx context.Context, c Claims) (User, error)

// Option configures a Provider.
type Option func(*config)

type config struct {
	issuer       string
	clientID     string
	clientSecret string
	redirectURL  string
	scopes       []string
	store        auth.SessionStore
	secret       []byte
	cookieOpts   []auth.CookieOption
	secure       bool
	client       *http.Client
	now          func() time.Time
	mapper       MapUserFunc
	skew         time.Duration
	flowTTL      time.Duration
	postLogout   string
	errorHandler func(http.ResponseWriter, *http.Request, error)
	flowCookie   string
	trustedAuds  []string
	stepUp       stepUp
}

// stepUp is what a login asks the issuer to re-check.
type stepUp struct {
	prompt string
	maxAge time.Duration
	hasAge bool
	acr    []string
}

// Issuer sets the issuer URL. It must equal the "iss" claim exactly.
func Issuer(u string) Option { return func(c *config) { c.issuer = u } }

// ClientID sets the OAuth client id.
func ClientID(id string) Option { return func(c *config) { c.clientID = id } }

// ClientSecret sets the client secret. Leave it unset for a public client.
func ClientSecret(s string) Option { return func(c *config) { c.clientSecret = s } }

// RedirectURL sets the absolute callback URL registered with the issuer.
func RedirectURL(u string) Option { return func(c *config) { c.redirectURL = u } }

// Scopes sets the requested scopes. "openid" is always included.
func Scopes(s ...string) Option { return func(c *config) { c.scopes = append([]string(nil), s...) } }

// Sessions sets the store for signed-in sessions.
func Sessions(s auth.SessionStore) Option { return func(c *config) { c.store = s } }

// Secret sets the HMAC key for the session and login-flow cookies; at least
// auth.MinSecretLen bytes.
func Secret(b []byte) Option { return func(c *config) { c.secret = append([]byte(nil), b...) } }

// CookieOptions configures the session cookie.
func CookieOptions(o ...auth.CookieOption) Option {
	return func(c *config) { c.cookieOpts = append(c.cookieOpts, o...) }
}

// Secure sets the Secure attribute on both cookies. It defaults to true; turn
// it off only for plain-HTTP local development.
func Secure(b bool) Option { return func(c *config) { c.secure = b } }

// HTTPClient sets the client used for discovery, JWKS, and token requests.
// The Provider uses a copy that refuses redirects, so the code, PKCE
// verifier, and client secret are never replayed to another URL.
func HTTPClient(h *http.Client) Option { return func(c *config) { c.client = h } }

// Clock sets the time source for token and cookie expiry.
func Clock(now func() time.Time) Option { return func(c *config) { c.now = now } }

// UserMapper sets how verified claims become a session user. The default
// uses "sub" as the subject and stores iss, email, and name.
func UserMapper(m MapUserFunc) Option { return func(c *config) { c.mapper = m } }

// TrustedAudiences lists the audiences besides the client id that an ID
// token may carry. A token whose "aud" names any other audience is rejected,
// even when "azp" is this client.
func TrustedAudiences(auds ...string) Option {
	return func(c *config) { c.trustedAuds = append(c.trustedAuds, auds...) }
}

// WithPrompt sets the prompt parameter of every login, such as "login" to
// make the issuer ask for credentials even with a live session there.
func WithPrompt(prompt string) Option { return func(c *config) { c.stepUp.prompt = prompt } }

// WithMaxAge sends max_age with every login and rejects an ID token whose
// auth_time is older than d, so a sign-in proves a recent authentication.
func WithMaxAge(d time.Duration) Option {
	return func(c *config) { c.stepUp.maxAge, c.stepUp.hasAge = max(d, 0), true }
}

// WithACRValues sends acr_values with every login and rejects an ID token
// whose acr is not one of them, so an MFA policy cannot be skipped.
func WithACRValues(acr ...string) Option {
	return func(c *config) { c.stepUp.acr = append([]string(nil), acr...) }
}

// ClockSkew sets the tolerance for exp, nbf, and iat. The default is one minute.
func ClockSkew(d time.Duration) Option { return func(c *config) { c.skew = d } }

// PostLogoutURL sets where LogoutHandler redirects. The default is "/".
func PostLogoutURL(u string) Option { return func(c *config) { c.postLogout = u } }

// ErrorHandler replaces the default plain-text error response of the
// handlers. err wraps one of the package's Err values.
func ErrorHandler(h func(http.ResponseWriter, *http.Request, error)) Option {
	return func(c *config) { c.errorHandler = h }
}

var (
	// ErrFlow means the login-flow cookie or state did not match.
	ErrFlow = errors.New("oidc: invalid login flow")
	// ErrToken means the ID token failed verification.
	ErrToken = errors.New("oidc: invalid id token")
	// ErrProvider means the issuer could not be reached or answered badly.
	ErrProvider = errors.New("oidc: provider error")
)

// Provider is an OIDC relying party. It implements auth.Authenticator.
type Provider struct {
	cfg     config
	cookie  *auth.SessionCookie
	flowKey []byte

	mu     sync.Mutex
	meta   *metadata
	keys   map[string]jwk
	keysAt time.Time
}

const loopbackOnlyHTTP = "must use https (http is allowed only for loopback hosts)"

// New returns a Provider. It does no I/O: discovery and JWKS are fetched on
// first use.
func New(opts ...Option) (*Provider, error) {
	c := config{
		secure: true, skew: time.Minute, flowTTL: 10 * time.Minute,
		postLogout: "/", flowCookie: "fletch_oidc_flow", now: time.Now,
	}
	for _, o := range opts {
		o(&c)
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.client == nil {
		c.client = &http.Client{Timeout: 10 * time.Second}
	}
	noRedirect := *c.client
	noRedirect.CheckRedirect = refuseRedirect
	c.client = &noRedirect
	if c.mapper == nil {
		c.mapper = defaultMapper
	}
	if err := checkURL("issuer", c.issuer); err != nil {
		return nil, err
	}
	if err := checkURL("redirect url", c.redirectURL); err != nil {
		return nil, err
	}
	if c.clientID == "" {
		return nil, errors.New("oidc: client id is required")
	}
	if c.store == nil {
		return nil, errors.New("oidc: session store is required")
	}
	if len(c.secret) < auth.MinSecretLen {
		return nil, fmt.Errorf("oidc: secret must be at least %d bytes", auth.MinSecretLen)
	}
	if !safeLocalPath(c.postLogout) {
		return nil, errors.New("oidc: post-logout url must be a local path")
	}
	if !slices.Contains(c.scopes, "openid") {
		c.scopes = append([]string{"openid"}, c.scopes...)
	}
	cookieOpts := append([]auth.CookieOption{auth.WithSecure(c.secure), auth.WithCookieClock(c.now)}, c.cookieOpts...)
	sc, err := auth.NewSessionCookie(c.store, deriveKey(c.secret, "session"), cookieOpts...)
	if err != nil {
		return nil, err
	}
	return &Provider{cfg: c, cookie: sc, flowKey: deriveKey(c.secret, "flow")}, nil
}

var errRedirect = errors.New("redirect refused")

func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("%w to %s", errRedirect, redactURL(req.URL.String()))
}

func checkURL(name, raw string) error {
	if raw == "" {
		return fmt.Errorf("oidc: %s is required", name)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" {
		return fmt.Errorf("oidc: %s must be an absolute URL", name)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopback(u.Hostname()) {
			return nil
		}
	}
	return fmt.Errorf("oidc: %s %s", name, loopbackOnlyHTTP)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func defaultMapper(_ context.Context, c Claims) (User, error) {
	data := map[string]string{"iss": c.Issuer}
	if c.Email != "" {
		data["email"] = c.Email
	}
	if c.Name != "" {
		data["name"] = c.Name
	}
	return User{Subject: c.Subject, Data: data}, nil
}

// Authenticate returns the subject of the request's session, or
// auth.ErrUnauthenticated.
func (p *Provider) Authenticate(r *http.Request) (string, error) {
	return p.cookie.Authenticate(r)
}

// Describe reports the provider for AX inspection. Secrets are redacted.
func (p *Provider) Describe() auth.Description {
	s := map[string]string{
		"issuer":        redactURL(p.cfg.issuer),
		"client_id":     p.cfg.clientID,
		"client_secret": "none",
		"redirect_url":  redactURL(p.cfg.redirectURL),
		"scopes":        strings.Join(p.cfg.scopes, " "),
		"flow":          "authorization_code",
		"pkce":          "S256",
		"id_token_algs": strings.Join(allowedAlgs, ","),
		"signing_key":   auth.Redacted,
		"flow_cookie":   p.cfg.flowCookie,
	}
	if p.cfg.clientSecret != "" {
		s["client_secret"] = auth.Redacted
	}
	for k, v := range p.cookie.Describe().Settings {
		s["session_"+k] = v
	}
	return auth.Description{Provider: "auth.oidc", Settings: s}
}

func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" {
		return auth.Redacted
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return clean.String()
}
