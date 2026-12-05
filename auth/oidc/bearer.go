package oidc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/fletchhq/fletch/auth"
)

// BearerOption configures NewBearer.
type BearerOption func(*bearerConfig)

type bearerConfig struct {
	audiences []string
	scopes    []string
	mapper    MapUserFunc
	client    *http.Client
	now       func() time.Time
	skew      time.Duration
}

// BearerAudiences lists the accepted audiences. A token is accepted when its
// "aud" or its "client_id" claim (Amazon Cognito access tokens carry no aud)
// names one of them. Required.
func BearerAudiences(aud ...string) BearerOption {
	return func(c *bearerConfig) { c.audiences = append(c.audiences, aud...) }
}

// RequireScopes rejects a token whose "scope" (space-separated) or "scp"
// claim lacks any of scopes.
func RequireScopes(scopes ...string) BearerOption {
	return func(c *bearerConfig) { c.scopes = append(c.scopes, scopes...) }
}

// BearerUserMapper sets how verified claims become the caller. The default
// uses "sub" as the subject and puts the space-separated Cognito groups
// ("cognito:groups") in Data["roles"] and the scopes in Data["scope"].
func BearerUserMapper(m MapUserFunc) BearerOption { return func(c *bearerConfig) { c.mapper = m } }

// BearerHTTPClient sets the client for discovery and JWKS requests.
func BearerHTTPClient(h *http.Client) BearerOption { return func(c *bearerConfig) { c.client = h } }

// BearerClock sets the time source for exp, nbf, and iat.
func BearerClock(now func() time.Time) BearerOption { return func(c *bearerConfig) { c.now = now } }

// BearerClockSkew sets the tolerance for exp, nbf, and iat. Default one minute.
func BearerClockSkew(d time.Duration) BearerOption { return func(c *bearerConfig) { c.skew = d } }

// BearerAuthenticator authenticates API requests by their
// "Authorization: Bearer <jwt>" access token, verified against the issuer's
// JWKS (RS256, ES256, ML-DSA-44/65/87). It implements
// auth.SessionAuthenticator, so auth.SessionMiddleware puts the caller and
// an auth.Session without an ID in the request context. Every rejected
// token is auth.ErrUnauthenticated; a token that lacks a required scope is
// also auth.ErrForbidden.
type BearerAuthenticator struct {
	p   *Provider
	cfg bearerConfig
}

// NewBearer returns a BearerAuthenticator for issuer. Like New it does no
// I/O: discovery and JWKS are fetched on first use and cached.
func NewBearer(issuer string, opts ...BearerOption) (*BearerAuthenticator, error) {
	c := bearerConfig{now: time.Now, skew: time.Minute}
	for _, o := range opts {
		o(&c)
	}
	if err := checkURL("issuer", issuer); err != nil {
		return nil, err
	}
	if len(c.audiences) == 0 {
		return nil, errors.New("oidc: a bearer authenticator needs at least one audience")
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.client == nil {
		c.client = &http.Client{Timeout: 10 * time.Second}
	}
	noRedirect := *c.client
	noRedirect.CheckRedirect = refuseRedirect
	if c.mapper == nil {
		c.mapper = defaultBearerMapper
	}
	p := &Provider{cfg: config{issuer: issuer, client: &noRedirect, now: c.now, skew: c.skew}}
	return &BearerAuthenticator{p: p, cfg: c}, nil
}

func defaultBearerMapper(_ context.Context, c Claims) (User, error) {
	data := map[string]string{"iss": c.Issuer}
	if roles := stringList(c.Raw["cognito:groups"]); len(roles) > 0 {
		data["roles"] = strings.Join(roles, " ")
	}
	if scopes := tokenScopes(c.Raw); len(scopes) > 0 {
		data["scope"] = strings.Join(scopes, " ")
	}
	return User{Subject: c.Subject, Data: data}, nil
}

// stringList reads a claim that is a string list, or one space-separated
// string.
func stringList(v any) []string {
	switch x := v.(type) {
	case string:
		return strings.Fields(x)
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func tokenScopes(raw map[string]any) []string {
	if s := stringList(raw["scope"]); len(s) > 0 {
		return s
	}
	return stringList(raw["scp"])
}

func unauthenticated(err error) error {
	return fmt.Errorf("%w: %w", auth.ErrUnauthenticated, err)
}

// VerifyToken checks raw and returns its claims.
func (b *BearerAuthenticator) VerifyToken(ctx context.Context, raw string) (Claims, error) {
	rc, all, err := b.p.verifySigned(ctx, raw)
	if errors.Is(err, ErrProvider) {
		return Claims{}, err
	}
	if err != nil {
		return Claims{}, unauthenticated(err)
	}
	if rc.Iss != b.p.cfg.issuer {
		return Claims{}, unauthenticated(fmt.Errorf("%w: issuer mismatch", ErrToken))
	}
	if rc.Sub == "" {
		return Claims{}, unauthenticated(fmt.Errorf("%w: missing sub", ErrToken))
	}
	if use, _ := all["token_use"].(string); use != "" && use != "access" {
		return Claims{}, unauthenticated(fmt.Errorf("%w: token_use %q is not an access token", ErrToken, use))
	}
	clientID, _ := all["client_id"].(string)
	if !slices.ContainsFunc(b.cfg.audiences, func(a string) bool { return slices.Contains(rc.Aud, a) || a == clientID }) {
		return Claims{}, unauthenticated(fmt.Errorf("%w: audience mismatch", ErrToken))
	}
	exp, iat, nbf, err := b.p.checkTimes(rc)
	if err != nil {
		return Claims{}, unauthenticated(err)
	}
	c := rc.claims(exp, iat, nbf, all)
	have := tokenScopes(all)
	for _, s := range b.cfg.scopes {
		if !slices.Contains(have, s) {
			return Claims{}, fmt.Errorf("%w: %w: missing scope %q", auth.ErrUnauthenticated, auth.ErrForbidden, s)
		}
	}
	return c, nil
}

// AuthenticateSession implements auth.SessionAuthenticator.
func (b *BearerAuthenticator) AuthenticateSession(r *http.Request) (auth.Session, error) {
	scheme, tok, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || strings.TrimSpace(tok) == "" {
		return auth.Session{}, auth.ErrUnauthenticated
	}
	c, err := b.VerifyToken(r.Context(), strings.TrimSpace(tok))
	if err != nil {
		return auth.Session{}, err
	}
	u, err := b.cfg.mapper(r.Context(), c)
	if err != nil {
		return auth.Session{}, unauthenticated(err)
	}
	if u.Subject == "" {
		return auth.Session{}, unauthenticated(fmt.Errorf("%w: mapper returned an empty subject", auth.ErrForbidden))
	}
	authTime := c.AuthTime
	if authTime.IsZero() {
		authTime = c.IssuedAt
	}
	return auth.Session{Subject: u.Subject, Data: u.Data, ExpiresAt: c.Expiry, AuthTime: authTime, AMR: c.AMR}, nil
}

// Authenticate implements auth.Authenticator.
func (b *BearerAuthenticator) Authenticate(r *http.Request) (string, error) {
	s, err := b.AuthenticateSession(r)
	return s.Subject, err
}

// Describe reports the authenticator for AX inspection.
func (b *BearerAuthenticator) Describe() auth.Description {
	s := map[string]string{
		"issuer":    redactURL(b.p.cfg.issuer),
		"audiences": strings.Join(b.cfg.audiences, " "),
		"algs":      strings.Join(allowedAlgs, ","),
	}
	if len(b.cfg.scopes) > 0 {
		s["required_scopes"] = strings.Join(b.cfg.scopes, " ")
	}
	return auth.Description{Provider: "auth.oidc.bearer", Settings: s}
}
