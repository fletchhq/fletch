package oidc

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	maxBody         = 1 << 20
	minRSABits      = 2048
	jwksMinInterval = 10 * time.Second
	jwksMaxAge      = time.Hour
)

type metadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	JWKSURI               string   `json:"jwks_uri"`
	TokenAuthMethods      []string `json:"token_endpoint_auth_methods_supported"`
}

type jwk struct {
	alg   string
	rsa   *rsa.PublicKey
	ec    *ecdsa.PublicKey
	mldsa *mldsa.PublicKey
}

func deriveKey(secret []byte, purpose string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte("fletch/auth/oidc/" + purpose))
	return m.Sum(nil)
}

func (p *Provider) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	res, err := p.cfg.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", u, res.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(res.Body, maxBody)).Decode(v)
}

func (p *Provider) metadata(ctx context.Context) (*metadata, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.meta != nil {
		return p.meta, nil
	}
	var m metadata
	u := strings.TrimSuffix(p.cfg.issuer, "/") + "/.well-known/openid-configuration"
	if err := p.getJSON(ctx, u, &m); err != nil {
		return nil, fmt.Errorf("%w: discovery: %v", ErrProvider, err)
	}
	if m.Issuer != p.cfg.issuer {
		return nil, fmt.Errorf("%w: discovery issuer %q does not match %q", ErrProvider, m.Issuer, p.cfg.issuer)
	}
	for name, v := range map[string]string{
		"authorization_endpoint": m.AuthorizationEndpoint,
		"token_endpoint":         m.TokenEndpoint,
		"jwks_uri":               m.JWKSURI,
	} {
		if err := checkURL(name, v); err != nil {
			return nil, fmt.Errorf("%w: discovery: %v", ErrProvider, err)
		}
	}
	p.meta = &m
	return p.meta, nil
}

// key returns the verification key for kid. The JWKS is refetched once it is
// older than jwksMaxAge, so retired keys stop verifying and a key replaced
// under the same kid is picked up, and when kid is unknown (key rotation), at
// most every jwksMinInterval.
func (p *Provider) key(ctx context.Context, kid, alg string) (jwk, error) {
	m, err := p.metadata(ctx)
	if err != nil {
		return jwk{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	age := p.cfg.now().Sub(p.keysAt)
	if p.keys != nil && age < jwksMaxAge {
		if k, ok := p.findKey(kid, alg); ok {
			return k, nil
		}
		if age < jwksMinInterval {
			return jwk{}, fmt.Errorf("%w: unknown key id %q", ErrToken, kid)
		}
	}
	var set struct {
		Keys []rawJWK `json:"keys"`
	}
	if err := p.getJSON(ctx, m.JWKSURI, &set); err != nil {
		return jwk{}, fmt.Errorf("%w: jwks: %v", ErrProvider, err)
	}
	keys := map[string]jwk{}
	for i, rk := range set.Keys {
		k, ok := rk.parse()
		if !ok {
			continue
		}
		id := rk.Kid
		if id == "" {
			id = fmt.Sprintf("\x00%d", i)
		}
		keys[id] = k
	}
	p.keys, p.keysAt = keys, p.cfg.now()
	if k, ok := p.findKey(kid, alg); ok {
		return k, nil
	}
	return jwk{}, fmt.Errorf("%w: unknown key id %q", ErrToken, kid)
}

func (p *Provider) findKey(kid, alg string) (jwk, bool) {
	if kid != "" {
		k, ok := p.keys[kid]
		return k, ok && k.alg == alg
	}
	var found []jwk
	for _, k := range p.keys {
		if k.alg == alg {
			found = append(found, k)
		}
	}
	if len(found) == 1 {
		return found[0], true
	}
	return jwk{}, false
}

type rawJWK struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	N   string `json:"n"`
	E   string `json:"e"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	Pub string `json:"pub"`
}

func (r rawJWK) parse() (jwk, bool) {
	if r.Use != "" && r.Use != "sig" {
		return jwk{}, false
	}
	switch r.Kty {
	case "RSA":
		if r.Alg != "" && r.Alg != "RS256" {
			return jwk{}, false
		}
		n, err1 := base64.RawURLEncoding.DecodeString(r.N)
		e, err2 := base64.RawURLEncoding.DecodeString(r.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			return jwk{}, false
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pub.N.BitLen() < minRSABits || pub.E < 3 || pub.E%2 == 0 {
			return jwk{}, false
		}
		return jwk{alg: "RS256", rsa: pub}, true
	case "EC":
		if r.Crv != "P-256" || (r.Alg != "" && r.Alg != "ES256") {
			return jwk{}, false
		}
		x, err1 := base64.RawURLEncoding.DecodeString(r.X)
		y, err2 := base64.RawURLEncoding.DecodeString(r.Y)
		if err1 != nil || err2 != nil || len(x) != 32 || len(y) != 32 {
			return jwk{}, false
		}
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), slices.Concat([]byte{4}, x, y))
		if err != nil {
			return jwk{}, false
		}
		return jwk{alg: "ES256", ec: pub}, true
	case "AKP":
		params, ok := mldsaParams(r.Alg)
		if !ok || r.Pub == "" {
			return jwk{}, false
		}
		raw, err := base64.RawURLEncoding.DecodeString(r.Pub)
		if err != nil {
			return jwk{}, false
		}
		pub, err := mldsa.NewPublicKey(params, raw)
		if err != nil {
			return jwk{}, false
		}
		return jwk{alg: r.Alg, mldsa: pub}, true
	}
	return jwk{}, false
}

func mldsaParams(alg string) (mldsa.Parameters, bool) {
	switch alg {
	case "ML-DSA-44":
		return mldsa.MLDSA44(), true
	case "ML-DSA-65":
		return mldsa.MLDSA65(), true
	case "ML-DSA-87":
		return mldsa.MLDSA87(), true
	}
	return mldsa.Parameters{}, false
}
