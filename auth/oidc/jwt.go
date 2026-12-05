package oidc

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

var allowedAlgs = []string{"RS256", "ES256", "ML-DSA-44", "ML-DSA-65", "ML-DSA-87"}

// Claims are the verified claims of an ID token.
type Claims struct {
	Issuer        string
	Subject       string
	Audience      []string
	AuthorizedBy  string
	Expiry        time.Time
	IssuedAt      time.Time
	NotBefore     time.Time
	Email         string
	EmailVerified bool
	Name          string
	// AuthTime is the auth_time claim: when the user last authenticated.
	AuthTime time.Time
	// AMR lists the authentication methods (amr), such as "pwd" and "mfa".
	AMR []string
	// ACR is the authentication context class (acr) that was satisfied.
	ACR string
	// Raw holds every claim as decoded JSON, numbers as json.Number.
	Raw map[string]any
}

type header struct {
	Alg  string   `json:"alg"`
	Kid  string   `json:"kid"`
	Crit []string `json:"crit"`
}

type audience []string

func (a *audience) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*a = audience{s}
		return nil
	}
	var l []string
	if err := json.Unmarshal(b, &l); err != nil {
		return err
	}
	*a = l
	return nil
}

type rawClaims struct {
	Iss           string       `json:"iss"`
	Sub           string       `json:"sub"`
	Aud           audience     `json:"aud"`
	Azp           string       `json:"azp"`
	Exp           *json.Number `json:"exp"`
	Iat           *json.Number `json:"iat"`
	Nbf           *json.Number `json:"nbf"`
	Nonce         *string      `json:"nonce"`
	AtHash        string       `json:"at_hash"`
	Email         string       `json:"email"`
	EmailVerified any          `json:"email_verified"`
	Name          string       `json:"name"`
	AuthTime      *json.Number `json:"auth_time"`
	AMR           []string     `json:"amr"`
	ACR           string       `json:"acr"`
}

func decodeSegment(s string) ([]byte, error) {
	return base64.RawURLEncoding.Strict().DecodeString(s)
}

func unixTime(n *json.Number) (time.Time, bool) {
	if n == nil {
		return time.Time{}, false
	}
	f, err := n.Float64()
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(int64(f), 0), true
}

// verifySigned checks the JWT's header and signature against the issuer's
// JWKS and decodes its claims.
func (p *Provider) verifySigned(ctx context.Context, raw string) (rawClaims, map[string]any, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return rawClaims{}, nil, fmt.Errorf("%w: malformed", ErrToken)
	}
	hb, err := decodeSegment(parts[0])
	if err != nil {
		return rawClaims{}, nil, fmt.Errorf("%w: header encoding", ErrToken)
	}
	var h header
	if err := json.Unmarshal(hb, &h); err != nil {
		return rawClaims{}, nil, fmt.Errorf("%w: header", ErrToken)
	}
	if !slices.Contains(allowedAlgs, h.Alg) {
		return rawClaims{}, nil, fmt.Errorf("%w: alg %q not allowed", ErrToken, h.Alg)
	}
	if len(h.Crit) > 0 {
		return rawClaims{}, nil, fmt.Errorf("%w: unsupported crit header", ErrToken)
	}
	sig, err := decodeSegment(parts[2])
	if err != nil {
		return rawClaims{}, nil, fmt.Errorf("%w: signature encoding", ErrToken)
	}
	k, err := p.key(ctx, h.Kid, h.Alg)
	if err != nil {
		return rawClaims{}, nil, err
	}
	if !verifySig(k, []byte(parts[0]+"."+parts[1]), sig) {
		return rawClaims{}, nil, fmt.Errorf("%w: bad signature", ErrToken)
	}

	pb, err := decodeSegment(parts[1])
	if err != nil {
		return rawClaims{}, nil, fmt.Errorf("%w: payload encoding", ErrToken)
	}
	var rc rawClaims
	dec := json.NewDecoder(bytes.NewReader(pb))
	dec.UseNumber()
	if err := dec.Decode(&rc); err != nil {
		return rawClaims{}, nil, fmt.Errorf("%w: payload", ErrToken)
	}
	all := map[string]any{}
	dec = json.NewDecoder(bytes.NewReader(pb))
	dec.UseNumber()
	if err := dec.Decode(&all); err != nil {
		return rawClaims{}, nil, fmt.Errorf("%w: payload", ErrToken)
	}
	return rc, all, nil
}

// checkTimes checks exp, iat, and nbf with the configured skew.
func (p *Provider) checkTimes(rc rawClaims) (exp, iat, nbf time.Time, err error) {
	now, skew := p.cfg.now(), p.cfg.skew
	exp, ok := unixTime(rc.Exp)
	if !ok || !now.Before(exp.Add(skew)) {
		return exp, iat, nbf, fmt.Errorf("%w: expired or missing exp", ErrToken)
	}
	iat, ok = unixTime(rc.Iat)
	if !ok || iat.After(now.Add(skew)) {
		return exp, iat, nbf, fmt.Errorf("%w: iat missing or in the future", ErrToken)
	}
	nbf, hasNbf := unixTime(rc.Nbf)
	if rc.Nbf != nil && (!hasNbf || nbf.After(now.Add(skew))) {
		return exp, iat, nbf, fmt.Errorf("%w: not yet valid", ErrToken)
	}
	return exp, iat, nbf, nil
}

// verifyIDToken checks the signature against the issuer's JWKS and the
// standard ID-token claims. accessToken may be empty.
func (p *Provider) verifyIDToken(ctx context.Context, raw, nonce, accessToken string) (Claims, error) {
	rc, all, err := p.verifySigned(ctx, raw)
	if err != nil {
		return Claims{}, err
	}

	if rc.Iss != p.cfg.issuer {
		return Claims{}, fmt.Errorf("%w: issuer mismatch", ErrToken)
	}
	if rc.Sub == "" {
		return Claims{}, fmt.Errorf("%w: missing sub", ErrToken)
	}
	if !slices.Contains(rc.Aud, p.cfg.clientID) {
		return Claims{}, fmt.Errorf("%w: audience mismatch", ErrToken)
	}
	if len(rc.Aud) > 1 && rc.Azp == "" {
		return Claims{}, fmt.Errorf("%w: azp required with multiple audiences", ErrToken)
	}
	if rc.Azp != "" && rc.Azp != p.cfg.clientID {
		return Claims{}, fmt.Errorf("%w: azp mismatch", ErrToken)
	}
	for _, a := range rc.Aud {
		if a != p.cfg.clientID && !slices.Contains(p.cfg.trustedAuds, a) {
			return Claims{}, fmt.Errorf("%w: untrusted audience %q", ErrToken, a)
		}
	}
	exp, iat, nbf, err := p.checkTimes(rc)
	if err != nil {
		return Claims{}, err
	}
	if rc.Nonce == nil || subtle.ConstantTimeCompare([]byte(*rc.Nonce), []byte(nonce)) != 1 || nonce == "" {
		return Claims{}, fmt.Errorf("%w: nonce mismatch", ErrToken)
	}
	if rc.AtHash != "" && accessToken != "" {
		sum := sha256.Sum256([]byte(accessToken))
		want := base64.RawURLEncoding.EncodeToString(sum[:len(sum)/2])
		if subtle.ConstantTimeCompare([]byte(want), []byte(rc.AtHash)) != 1 {
			return Claims{}, fmt.Errorf("%w: at_hash mismatch", ErrToken)
		}
	}
	return rc.claims(exp, iat, nbf, all), nil
}

func (rc rawClaims) claims(exp, iat, nbf time.Time, all map[string]any) Claims {
	verified, _ := rc.EmailVerified.(bool)
	if s, ok := rc.EmailVerified.(string); ok {
		verified = s == "true"
	}
	authTime, _ := unixTime(rc.AuthTime)
	return Claims{
		Issuer: rc.Iss, Subject: rc.Sub, Audience: rc.Aud, AuthorizedBy: rc.Azp,
		Expiry: exp, IssuedAt: iat, NotBefore: nbf,
		Email: rc.Email, EmailVerified: verified, Name: rc.Name,
		AuthTime: authTime, AMR: rc.AMR, ACR: rc.ACR, Raw: all,
	}
}

func verifySig(k jwk, signingInput, sig []byte) bool {
	digest := sha256.Sum256(signingInput)
	switch {
	case k.alg == "RS256" && k.rsa != nil:
		return rsa.VerifyPKCS1v15(k.rsa, crypto.SHA256, digest[:], sig) == nil
	case k.alg == "ES256" && k.ec != nil:
		if len(sig) != 64 {
			return false
		}
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(k.ec, digest[:], r, s)
	case k.mldsa != nil:
		params, ok := mldsaParams(k.alg)
		return ok && k.mldsa.Parameters() == params && mldsa.Verify(k.mldsa, signingInput, sig, nil) == nil
	}
	return false
}
