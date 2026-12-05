// Package oauth is an OAuth 2.0 authorization code client with PKCE (S256)
// and ready-made providers for Google, GitHub, Apple, Discord, Microsoft,
// Slack, X, LinkedIn, GitLab, Facebook and any OpenID Connect issuer. A
// Registry serves several providers with account linking and unlinking.
// It uses only net/http and encoding/json, and depends on the auth module for
// sessions.
//
// Profiles come from the provider's userinfo API, called with the access
// token received on the back channel over TLS. The ID token is not parsed;
// use auth/oidc when you need ID token verification.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

var (
	// ErrExchange means the token endpoint refused the code or answered badly.
	ErrExchange = errors.New("oauth: token exchange failed")
	// ErrProfile means the user profile could not be fetched or is unusable.
	ErrProfile = errors.New("oauth: profile fetch failed")
	// ErrProvider means provider discovery failed.
	ErrProvider = errors.New("oauth: provider error")
	// ErrRefresh means the token endpoint refused a refresh or answered badly.
	ErrRefresh = errors.New("oauth: token refresh failed")
)

// Endpoint holds a provider's URLs.
type Endpoint struct {
	AuthURL     string
	TokenURL    string
	UserInfoURL string
	// AuthParams are extra authorization request parameters, such as
	// access_type=offline.
	AuthParams url.Values
	// BasicAuth sends the client secret in an Authorization header instead of
	// the token request body.
	BasicAuth bool
}

// Profile is the signed-in user as the provider describes them.
type Profile struct {
	Provider      string
	Subject       string
	Email         string
	EmailVerified bool
	Name          string
	Picture       string
	// Raw is the provider's userinfo document.
	Raw map[string]any
}

// Token is the token endpoint's answer.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	IDToken      string    `json:"id_token,omitempty"`
	TokenType    string    `json:"token_type,omitempty"`
	Scope        string    `json:"scope,omitempty"`
	Expiry       time.Time `json:"expiry,omitempty"`
}

// ProfileFunc loads the user profile for an access token.
type ProfileFunc func(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error)

// Preset describes a provider.
type Preset struct {
	Name     string
	Endpoint Endpoint
	// Scopes are requested unless Config.Scopes is set.
	Scopes  []string
	Profile ProfileFunc
	// IDTokenProfile builds the profile from the token response's ID token
	// for providers without a userinfo endpoint (Apple). Used when Profile
	// is nil.
	IDTokenProfile IDTokenProfileFunc
	// Augment merges extra callback parameters into the profile, such as
	// Apple's first-login-only "user" form field. Parameters are untrusted.
	Augment func(p Profile, params url.Values) Profile
}

// IDTokenCheck is what an IDTokenProfileFunc validates the ID token against.
type IDTokenCheck struct {
	ClientID string
	// Nonce is the nonce sent in the authorization request. Empty means none
	// was sent.
	Nonce string
	Now   time.Time
}

// IDTokenProfileFunc builds a profile from an ID token received directly
// from the token endpoint over TLS. The signature is not verified, which
// OpenID Connect Core 3.1.3.7 permits for that channel; claims are.
type IDTokenProfileFunc func(idToken string, chk IDTokenCheck) (Profile, error)

// Config configures a Client.
type Config struct {
	Preset
	ClientID     string
	ClientSecret string
	// ClientSecretFunc supplies the client secret per token request and takes
	// precedence over ClientSecret. Apple needs this: its secret is a
	// short-lived signed JWT.
	ClientSecretFunc func(ctx context.Context) (string, error)
	// RedirectURL is the absolute callback URL registered with the provider.
	RedirectURL string
	// Scopes replace the preset's scopes when non-empty.
	Scopes []string
	// HTTPClient is used for token and profile requests. The Client uses a
	// copy that refuses redirects. Default: a 10s-timeout client.
	HTTPClient *http.Client
	// Now overrides the clock for tests.
	Now func() time.Time
}

// Client runs the authorization code flow against one provider.
type Client struct {
	cfg    Config
	client *http.Client
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func checkURL(name, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" {
		return fmt.Errorf("oauth: %s must be an absolute URL", name)
	}
	if u.Scheme == "https" || (u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil
	}
	return fmt.Errorf("oauth: %s must use https (http is allowed only for loopback hosts)", name)
}

// New validates cfg and returns a Client. It does no I/O.
func New(cfg Config) (*Client, error) {
	if cfg.ClientID == "" {
		return nil, errors.New("oauth: client id is required")
	}
	if cfg.Name == "" {
		return nil, errors.New("oauth: preset needs a name")
	}
	for name, raw := range map[string]string{"auth url": cfg.Endpoint.AuthURL, "token url": cfg.Endpoint.TokenURL, "redirect url": cfg.RedirectURL} {
		if err := checkURL(name, raw); err != nil {
			return nil, err
		}
	}
	if cfg.Endpoint.UserInfoURL != "" {
		if err := checkURL("userinfo url", cfg.Endpoint.UserInfoURL); err != nil {
			return nil, err
		}
	}
	if cfg.Profile == nil && cfg.IDTokenProfile == nil {
		return nil, errors.New("oauth: preset needs a profile function")
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	c := *hc
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("oauth: redirect refused") }
	return &Client{cfg: cfg, client: &c}, nil
}

// Name returns the provider name.
func (c *Client) Name() string { return c.cfg.Name }

// Augment merges extra callback parameters into the profile using the
// preset's Augment hook. Without a hook it returns p unchanged.
func (c *Client) Augment(p Profile, params url.Values) Profile {
	if c.cfg.Augment == nil {
		return p
	}
	return c.cfg.Augment(p, params)
}

// NewVerifier returns a random PKCE code verifier (43 characters).
func NewVerifier() (string, error) { return randomToken() }

// Challenge returns the S256 code challenge for a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func randomToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func (c *Client) scopes() []string {
	if len(c.cfg.Scopes) > 0 {
		return c.cfg.Scopes
	}
	return c.cfg.Preset.Scopes
}

// AuthCodeURL returns the URL to send the browser to. The state ties the
// response to the request; the verifier's S256 challenge is sent and the
// verifier itself is kept for Exchange.
func (c *Client) AuthCodeURL(state, verifier string) string {
	return c.AuthCodeURLWith(state, verifier, nil)
}

// AuthCodeURLWith is AuthCodeURL with extra authorization parameters, such
// as an OpenID Connect nonce. Extra parameters cannot override the core
// ones (response_type, client_id, redirect_uri, state, PKCE, scope).
func (c *Client) AuthCodeURLWith(state, verifier string, extra url.Values) string {
	u, _ := url.Parse(c.cfg.Endpoint.AuthURL)
	q := u.Query()
	for k, vs := range c.cfg.Endpoint.AuthParams {
		q[k] = slices.Clone(vs)
	}
	for k, vs := range extra {
		q[k] = slices.Clone(vs)
	}
	q.Set("response_type", "code")
	q.Set("client_id", c.cfg.ClientID)
	q.Set("redirect_uri", c.cfg.RedirectURL)
	q.Set("state", state)
	q.Set("code_challenge", Challenge(verifier))
	q.Set("code_challenge_method", "S256")
	if s := c.scopes(); len(s) > 0 {
		q.Set("scope", strings.Join(s, " "))
	}
	u.RawQuery = q.Encode()
	return u.String()
}

// Exchange trades an authorization code and its PKCE verifier for tokens.
func (c *Client) Exchange(ctx context.Context, code, verifier string) (Token, error) {
	return c.tokenRequest(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {c.cfg.RedirectURL},
		"code_verifier": {verifier},
	}, ErrExchange)
}

// Refresh trades a refresh token for new tokens. When the provider does not
// rotate the refresh token, the returned Token keeps the one passed in.
func (c *Client) Refresh(ctx context.Context, refreshToken string) (*Token, error) {
	if refreshToken == "" {
		return nil, fmt.Errorf("%w: refresh token is required", ErrRefresh)
	}
	tok, err := c.tokenRequest(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}, ErrRefresh)
	if err != nil {
		return nil, err
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = refreshToken
	}
	return &tok, nil
}

func (c *Client) secret(ctx context.Context) (string, error) {
	if c.cfg.ClientSecretFunc != nil {
		return c.cfg.ClientSecretFunc(ctx)
	}
	return c.cfg.ClientSecret, nil
}

func (c *Client) formPost() bool {
	return c.cfg.Endpoint.AuthParams.Get("response_mode") == "form_post"
}

func (c *Client) tokenRequest(ctx context.Context, form url.Values, sentinel error) (Token, error) {
	secret, err := c.secret(ctx)
	if err != nil {
		return Token{}, fmt.Errorf("%w: client secret: %v", sentinel, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.Endpoint.TokenURL, nil)
	if err != nil {
		return Token{}, err
	}
	if c.cfg.Endpoint.BasicAuth {
		req.SetBasicAuth(url.QueryEscape(c.cfg.ClientID), url.QueryEscape(secret))
	} else {
		form.Set("client_id", c.cfg.ClientID)
		if secret != "" {
			form.Set("client_secret", secret)
		}
	}
	body := form.Encode()
	req.Body = io.NopCloser(strings.NewReader(body))
	req.ContentLength = int64(len(body))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(body)), nil }
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("%w: %v", sentinel, redactErr(err))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var raw struct {
		Token
		ExpiresIn json.Number `json:"expires_in"`
		Error     string      `json:"error"`
		ErrorDesc string      `json:"error_description"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return Token{}, fmt.Errorf("%w: status %d, unreadable body", sentinel, resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 || raw.Error != "" {
		return Token{}, fmt.Errorf("%w: status %d %s", sentinel, resp.StatusCode, raw.Error)
	}
	if raw.AccessToken == "" {
		return Token{}, fmt.Errorf("%w: no access token", sentinel)
	}
	tok := raw.Token
	if n, err := raw.ExpiresIn.Int64(); err == nil && n > 0 {
		tok.Expiry = c.cfg.Now().Add(time.Duration(n) * time.Second)
	}
	return tok, nil
}

func redactErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return fmt.Errorf("%s: %v", ue.Op, ue.Err)
	}
	return err
}

// FetchProfile loads the user's profile with the access token.
func (c *Client) FetchProfile(ctx context.Context, tok Token) (Profile, error) {
	return c.FetchProfileWithNonce(ctx, tok, "")
}

// FetchProfileWithNonce is FetchProfile for flows that sent an OpenID Connect
// nonce: providers that read the ID token require it to match.
func (c *Client) FetchProfileWithNonce(ctx context.Context, tok Token, nonce string) (Profile, error) {
	var p Profile
	var err error
	if c.cfg.Profile != nil {
		p, err = c.cfg.Profile(ctx, c.client, c.cfg.Endpoint, tok)
	} else {
		p, err = c.cfg.IDTokenProfile(tok.IDToken, IDTokenCheck{ClientID: c.cfg.ClientID, Nonce: nonce, Now: c.cfg.Now()})
	}
	if err != nil {
		return Profile{}, err
	}
	if p.Subject == "" {
		return Profile{}, fmt.Errorf("%w: provider returned no subject", ErrProfile)
	}
	p.Provider = c.cfg.Name
	return p, nil
}

func getJSON(ctx context.Context, client *http.Client, rawURL string, tok Token, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrProfile, redactErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: status %d", ErrProfile, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v); err != nil {
		return fmt.Errorf("%w: %v", ErrProfile, err)
	}
	return nil
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

func boolean(m map[string]any, k string) bool {
	switch v := m[k].(type) {
	case bool:
		return v
	case string:
		return v == "true"
	}
	return false
}

// oidcProfile maps standard OIDC userinfo claims.
func oidcProfile(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error) {
	if ep.UserInfoURL == "" {
		return Profile{}, fmt.Errorf("%w: no userinfo endpoint", ErrProfile)
	}
	var raw map[string]any
	if err := getJSON(ctx, client, ep.UserInfoURL, tok, &raw); err != nil {
		return Profile{}, err
	}
	name := str(raw, "name")
	if name == "" {
		name = str(raw, "preferred_username")
	}
	return Profile{Subject: str(raw, "sub"), Email: str(raw, "email"), EmailVerified: boolean(raw, "email_verified"), Name: name, Picture: str(raw, "picture"), Raw: raw}, nil
}

// Google returns the preset for Sign in with Google.
func Google() Preset {
	return Preset{
		Name: "google",
		Endpoint: Endpoint{
			AuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL:    "https://oauth2.googleapis.com/token",
			UserInfoURL: "https://openidconnect.googleapis.com/v1/userinfo",
		},
		Scopes:  []string{"openid", "email", "profile"},
		Profile: oidcProfile,
	}
}

// GitHub returns the preset for Sign in with GitHub. The subject is the
// numeric user ID. The email is the primary verified address from
// /user/emails (needs the user:email scope, which the preset requests).
func GitHub() Preset {
	return Preset{
		Name: "github",
		Endpoint: Endpoint{
			AuthURL:     "https://github.com/login/oauth/authorize",
			TokenURL:    "https://github.com/login/oauth/access_token",
			UserInfoURL: "https://api.github.com/user",
		},
		Scopes:  []string{"read:user", "user:email"},
		Profile: githubProfile,
	}
}

func githubProfile(ctx context.Context, client *http.Client, ep Endpoint, tok Token) (Profile, error) {
	var raw map[string]any
	if err := getJSON(ctx, client, ep.UserInfoURL, tok, &raw); err != nil {
		return Profile{}, err
	}
	id, ok := raw["id"].(float64)
	if !ok || id <= 0 {
		return Profile{}, fmt.Errorf("%w: no user id", ErrProfile)
	}
	p := Profile{Subject: fmt.Sprintf("%d", int64(id)), Name: str(raw, "name"), Picture: str(raw, "avatar_url"), Raw: raw}
	if p.Name == "" {
		p.Name = str(raw, "login")
	}
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if err := getJSON(ctx, client, strings.TrimRight(ep.UserInfoURL, "/")+"/emails", tok, &emails); err == nil {
		for _, e := range emails {
			if e.Primary && e.Verified {
				p.Email, p.EmailVerified = e.Email, true
				break
			}
		}
	}
	return p, nil
}

// OIDC discovers a generic OpenID Connect issuer's endpoints and returns a
// preset for it. The issuer must be https (or loopback http) and the
// discovery document must name the same issuer. A nil client uses a default.
func OIDC(ctx context.Context, issuer string, client *http.Client) (Preset, error) {
	if err := checkURL("issuer", issuer); err != nil {
		return Preset{}, err
	}
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	c := *client
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }
	var doc struct {
		Issuer                string   `json:"issuer"`
		AuthorizationEndpoint string   `json:"authorization_endpoint"`
		TokenEndpoint         string   `json:"token_endpoint"`
		UserinfoEndpoint      string   `json:"userinfo_endpoint"`
		AuthMethods           []string `json:"token_endpoint_auth_methods_supported"`
		Scopes                []string `json:"scopes_supported"`
		PKCE                  []string `json:"code_challenge_methods_supported"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(issuer, "/")+"/.well-known/openid-configuration", nil)
	if err != nil {
		return Preset{}, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return Preset{}, fmt.Errorf("%w: %v", ErrProvider, redactErr(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Preset{}, fmt.Errorf("%w: discovery status %d", ErrProvider, resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&doc); err != nil {
		return Preset{}, fmt.Errorf("%w: discovery document: %v", ErrProvider, err)
	}
	if strings.TrimRight(doc.Issuer, "/") != strings.TrimRight(issuer, "/") {
		return Preset{}, fmt.Errorf("%w: issuer mismatch", ErrProvider)
	}
	if doc.AuthorizationEndpoint == "" || doc.TokenEndpoint == "" || doc.UserinfoEndpoint == "" {
		return Preset{}, fmt.Errorf("%w: discovery document lacks endpoints", ErrProvider)
	}
	if len(doc.PKCE) > 0 && !slices.Contains(doc.PKCE, "S256") {
		return Preset{}, fmt.Errorf("%w: issuer does not support PKCE S256", ErrProvider)
	}
	ep := Endpoint{AuthURL: doc.AuthorizationEndpoint, TokenURL: doc.TokenEndpoint, UserInfoURL: doc.UserinfoEndpoint}
	if len(doc.AuthMethods) > 0 && !slices.Contains(doc.AuthMethods, "client_secret_post") && slices.Contains(doc.AuthMethods, "client_secret_basic") {
		ep.BasicAuth = true
	}
	return Preset{Name: "oidc", Endpoint: ep, Scopes: []string{"openid", "email", "profile"}, Profile: oidcProfile}, nil
}
