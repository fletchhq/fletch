package jwt

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// KeySource finds the verification key for a token.
type KeySource interface {
	// Key returns the key for kid and alg. kid may be empty when the token
	// has none. It returns ErrUnknownKey when nothing matches.
	Key(ctx context.Context, kid string, alg Algorithm) (Key, error)
}

// Keys is a fixed KeySet. A token without a kid matches only when exactly one
// key has the token's algorithm.
type Keys []Key

// Key implements KeySource.
func (ks Keys) Key(_ context.Context, kid string, alg Algorithm) (Key, error) {
	var found []Key
	for _, k := range ks {
		if k.alg != alg {
			continue
		}
		if kid != "" && k.id == kid {
			return k, nil
		}
		if kid == "" {
			found = append(found, k)
		}
	}
	if kid == "" && len(found) == 1 {
		return found[0], nil
	}
	return Key{}, ErrUnknownKey
}

// Verifier validates tokens.
type Verifier struct {
	// Keys finds verification keys. Required.
	Keys KeySource
	// Issuer, when set, must equal the token's iss.
	Issuer string
	// Audience, when set, must be among the token's aud.
	Audience string
	// Algorithms limits the accepted algorithms. Empty accepts every
	// supported algorithm.
	Algorithms []Algorithm
	// Leeway is the clock skew allowed for exp, nbf and iat. Default 30s.
	Leeway time.Duration
	// Use is the required token_use claim ("access" by default). A token
	// without the claim is treated as an access token.
	Use string
	// Now overrides the clock for tests.
	Now func() time.Time
}

func (v *Verifier) allowed(a Algorithm) bool {
	if len(v.Algorithms) == 0 {
		switch a {
		case HS256, RS256, ES256, EdDSA, MLDSA44, MLDSA65, MLDSA87:
			return true
		}
		return false
	}
	for _, x := range v.Algorithms {
		if x == a {
			return true
		}
	}
	return false
}

// Verify checks the signature, exp (required), nbf, iss, aud and token_use,
// and returns the claims. Errors wrap ErrInvalidToken; an expired token also
// wraps ErrExpired.
func (v *Verifier) Verify(ctx context.Context, token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return Claims{}, invalid("not a compact JWS")
	}
	hb, err := unb64(parts[0])
	if err != nil {
		return Claims{}, invalid("header encoding")
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return Claims{}, invalid("header JSON")
	}
	alg := Algorithm(h.Alg)
	if !v.allowed(alg) {
		return Claims{}, invalid("algorithm %q is not accepted", h.Alg)
	}
	sig, err := unb64(parts[2])
	if err != nil {
		return Claims{}, invalid("signature encoding")
	}
	key, err := v.Keys.Key(ctx, h.Kid, alg)
	if err != nil {
		return Claims{}, invalid("%v", err)
	}
	if key.alg != alg || !key.verify([]byte(parts[0]+"."+parts[1]), sig) {
		return Claims{}, invalid("bad signature")
	}
	cb, err := unb64(parts[1])
	if err != nil {
		return Claims{}, invalid("payload encoding")
	}
	var c Claims
	if err := json.Unmarshal(cb, &c); err != nil {
		return Claims{}, invalid("payload: %v", err)
	}
	now := time.Now
	if v.Now != nil {
		now = v.Now
	}
	leeway := v.Leeway
	if leeway == 0 {
		leeway = 30 * time.Second
	}
	t := now()
	if c.Expiry.IsZero() {
		return Claims{}, invalid("missing exp")
	}
	if !t.Before(c.Expiry.Add(leeway)) {
		return Claims{}, errors.Join(ErrInvalidToken, ErrExpired)
	}
	if !c.NotBefore.IsZero() && t.Add(leeway).Before(c.NotBefore) {
		return Claims{}, invalid("not yet valid")
	}
	if !c.IssuedAt.IsZero() && t.Add(leeway).Before(c.IssuedAt) {
		return Claims{}, invalid("issued in the future")
	}
	if v.Issuer != "" && c.Issuer != v.Issuer {
		return Claims{}, invalid("wrong issuer")
	}
	if v.Audience != "" && !c.HasAudience(v.Audience) {
		return Claims{}, invalid("wrong audience")
	}
	want := v.Use
	if want == "" {
		want = UseAccess
	}
	got := c.String("token_use")
	if got == "" {
		got = UseAccess
	}
	if got != want {
		return Claims{}, invalid("token_use is %q, want %q", got, want)
	}
	return c, nil
}
