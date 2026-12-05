package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	appleIssuer = "https://appleid.apple.com"
	// AppleMaxSecretTTL is the longest lifetime Apple accepts for a client
	// secret (180 days).
	AppleMaxSecretTTL = 180 * 24 * time.Hour

	appleDefaultTTL = 24 * time.Hour
	appleIATSkew    = time.Minute
)

// ErrAppleKey means the Sign in with Apple private key is unusable.
var ErrAppleKey = errors.New("oauth: invalid apple private key")

// ErrIDToken means an ID token is malformed, expired or not meant for this
// client.
var ErrIDToken = errors.New("oauth: invalid id token")

// AppleSecret configures the ES256 JWT that Sign in with Apple uses as the
// client secret.
type AppleSecret struct {
	TeamID string
	// ClientID is the Services ID (or app bundle ID).
	ClientID string
	KeyID    string
	// PrivateKeyPEM is the .p8 file: a PKCS#8 ECDSA P-256 private key.
	PrivateKeyPEM []byte
	// TTL is how long each generated secret is valid. Default 24h, capped at
	// AppleMaxSecretTTL.
	TTL time.Duration
	// Now overrides the clock for tests.
	Now func() time.Time
}

// AppleSecretSource mints and caches Apple client secrets. It is safe for
// concurrent use.
type AppleSecretSource struct {
	cfg AppleSecret
	key *ecdsa.PrivateKey
	ttl time.Duration

	mu     sync.Mutex
	cached string
	renew  time.Time
}

// NewAppleSecretSource validates cfg and parses the private key.
func NewAppleSecretSource(cfg AppleSecret) (*AppleSecretSource, error) {
	if cfg.TeamID == "" || cfg.ClientID == "" || cfg.KeyID == "" {
		return nil, errors.New("oauth: apple team id, client id and key id are required")
	}
	key, err := parseAppleKey(cfg.PrivateKeyPEM)
	if err != nil {
		return nil, err
	}
	ttl := cfg.TTL
	if ttl <= 0 {
		ttl = appleDefaultTTL
	}
	if ttl > AppleMaxSecretTTL-appleIATSkew {
		ttl = AppleMaxSecretTTL - appleIATSkew
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &AppleSecretSource{cfg: cfg, key: key, ttl: ttl}, nil
}

func parseAppleKey(pemBytes []byte) (*ecdsa.PrivateKey, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, fmt.Errorf("%w: no PEM block", ErrAppleKey)
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("%w: not PKCS#8", ErrAppleKey)
	}
	key, ok := parsed.(*ecdsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("%w: not an ECDSA key", ErrAppleKey)
	}
	if key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("%w: curve must be P-256", ErrAppleKey)
	}
	return key, nil
}

// Secret returns a valid client secret, generating a new one when the cached
// secret is within its renewal margin (a tenth of its lifetime, at least a
// minute). Pass it as Config.ClientSecretFunc.
func (s *AppleSecretSource) Secret(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.cfg.Now()
	if s.cached != "" && now.Before(s.renew) {
		return s.cached, nil
	}
	secret, err := s.sign(now)
	if err != nil {
		return "", err
	}
	margin := max(s.ttl/10, time.Minute)
	if margin > s.ttl {
		margin = s.ttl / 2
	}
	s.cached, s.renew = secret, now.Add(s.ttl-margin)
	return secret, nil
}

// AppleClientSecret generates a single Apple client secret JWT, valid for
// cfg.TTL. Prefer an AppleSecretSource, which caches.
func AppleClientSecret(cfg AppleSecret) (string, error) {
	s, err := NewAppleSecretSource(cfg)
	if err != nil {
		return "", err
	}
	return s.Secret(context.Background())
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (s *AppleSecretSource) sign(now time.Time) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "ES256", "kid": s.cfg.KeyID, "typ": "JWT"})
	claims, _ := json.Marshal(map[string]any{
		"iss": s.cfg.TeamID,
		"iat": now.Add(-appleIATSkew).Unix(),
		"exp": now.Add(s.ttl).Unix(),
		"aud": appleIssuer,
		"sub": s.cfg.ClientID,
	})
	signing := b64(header) + "." + b64(claims)
	digest := sha256.Sum256([]byte(signing))
	der, err := ecdsa.SignASN1(rand.Reader, s.key, digest[:])
	if err != nil {
		return "", err
	}
	var sig struct{ R, S *big.Int }
	if _, err := asn1.Unmarshal(der, &sig); err != nil {
		return "", err
	}
	raw := make([]byte, 64)
	sig.R.FillBytes(raw[:32])
	sig.S.FillBytes(raw[32:])
	return signing + "." + b64(raw), nil
}

// Apple returns the preset for Sign in with Apple. Apple has no userinfo
// endpoint: the profile comes from the ID token, whose subject, email and
// email_verified claims are trusted. The authorization request uses
// response_mode=form_post, so Apple posts the callback; Login and Registry
// accept that POST. Name and email from the first-login "user" form field
// are merged by Augment but never mark the email verified.
//
// Pair it with Config.ClientSecretFunc set to an AppleSecretSource's Secret,
// or use AppleConfig.
func Apple() Preset {
	return Preset{
		Name: "apple",
		Endpoint: Endpoint{
			AuthURL:    "https://appleid.apple.com/auth/authorize",
			TokenURL:   "https://appleid.apple.com/auth/token",
			AuthParams: url.Values{"response_mode": {"form_post"}},
		},
		Scopes:         []string{"name", "email"},
		IDTokenProfile: appleIDTokenProfile,
		Augment: func(p Profile, params url.Values) Profile {
			merged, err := MergeAppleUser(p, params.Get("user"))
			if err != nil {
				return p
			}
			return merged
		},
	}
}

// AppleConfig returns a Config for Sign in with Apple whose client secret is
// generated and cached from a.
func AppleConfig(a AppleSecret, redirectURL string) (Config, error) {
	src, err := NewAppleSecretSource(a)
	if err != nil {
		return Config{}, err
	}
	return Config{Preset: Apple(), ClientID: a.ClientID, ClientSecretFunc: src.Secret, RedirectURL: redirectURL, Now: a.Now}, nil
}

type idClaims struct {
	Issuer        string          `json:"iss"`
	Audience      json.RawMessage `json:"aud"`
	Expires       json.Number     `json:"exp"`
	IssuedAt      json.Number     `json:"iat"`
	Subject       string          `json:"sub"`
	Nonce         string          `json:"nonce"`
	Email         string          `json:"email"`
	EmailVerified any             `json:"email_verified"`
}

func (c idClaims) audiences() []string {
	var one string
	if json.Unmarshal(c.Audience, &one) == nil {
		return []string{one}
	}
	var many []string
	_ = json.Unmarshal(c.Audience, &many)
	return many
}

func appleIDTokenProfile(idToken string, chk IDTokenCheck) (Profile, error) {
	parts := strings.Split(idToken, ".")
	if len(parts) != 3 {
		return Profile{}, fmt.Errorf("%w: not a JWT", ErrIDToken)
	}
	hb, err := base64.RawURLEncoding.DecodeString(parts[0])
	var hdr struct {
		Alg string `json:"alg"`
	}
	if err != nil || json.Unmarshal(hb, &hdr) != nil || hdr.Alg == "" || strings.EqualFold(hdr.Alg, "none") {
		return Profile{}, fmt.Errorf("%w: bad header", ErrIDToken)
	}
	pb, err := base64.RawURLEncoding.DecodeString(parts[1])
	var cl idClaims
	if err != nil || json.Unmarshal(pb, &cl) != nil {
		return Profile{}, fmt.Errorf("%w: bad payload", ErrIDToken)
	}
	if cl.Issuer != appleIssuer {
		return Profile{}, fmt.Errorf("%w: wrong issuer", ErrIDToken)
	}
	ok := false
	for _, a := range cl.audiences() {
		if a == chk.ClientID {
			ok = true
		}
	}
	if !ok {
		return Profile{}, fmt.Errorf("%w: wrong audience", ErrIDToken)
	}
	exp, err := cl.Expires.Int64()
	if err != nil || !chk.Now.Before(time.Unix(exp, 0)) {
		return Profile{}, fmt.Errorf("%w: expired", ErrIDToken)
	}
	if iat, err := cl.IssuedAt.Int64(); err == nil && time.Unix(iat, 0).After(chk.Now.Add(appleIATSkew)) {
		return Profile{}, fmt.Errorf("%w: issued in the future", ErrIDToken)
	}
	if chk.Nonce != "" && subtle.ConstantTimeCompare([]byte(cl.Nonce), []byte(chk.Nonce)) != 1 {
		return Profile{}, fmt.Errorf("%w: nonce mismatch", ErrIDToken)
	}
	if cl.Subject == "" {
		return Profile{}, fmt.Errorf("%w: no subject", ErrIDToken)
	}
	var raw map[string]any
	_ = json.Unmarshal(pb, &raw)
	verified := false
	switch v := cl.EmailVerified.(type) {
	case bool:
		verified = v
	case string:
		verified = v == "true"
	}
	return Profile{Subject: cl.Subject, Email: cl.Email, EmailVerified: cl.Email != "" && verified, Raw: raw}, nil
}

const appleUserMax = 4096

// MergeAppleUser merges Apple's first-login-only "user" form field
// ({"name":{"firstName":"..","lastName":".."},"email":".."}) into p. The
// field is not signed, so it only fills a missing name, and fills a missing
// email without marking it verified.
func MergeAppleUser(p Profile, raw string) (Profile, error) {
	if raw == "" {
		return p, nil
	}
	if len(raw) > appleUserMax {
		return p, errors.New("oauth: apple user field too large")
	}
	var u struct {
		Name struct {
			First string `json:"firstName"`
			Last  string `json:"lastName"`
		} `json:"name"`
		Email string `json:"email"`
	}
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		return p, fmt.Errorf("oauth: apple user field: %w", err)
	}
	if p.Name == "" {
		p.Name = cleanName(u.Name.First + " " + u.Name.Last)
	}
	if p.Email == "" && strings.Count(u.Email, "@") == 1 && len(u.Email) <= 254 && !strings.ContainsAny(u.Email, " \r\n\t") {
		p.Email = u.Email
	}
	return p, nil
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "")
	}
	return s
}
