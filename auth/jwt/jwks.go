package jwt

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// JWKS is a KeySource that fetches a JSON Web Key Set over HTTPS and caches
// it. A token with an unknown kid triggers one refetch (at most one per
// MinRefresh), which picks up rotated keys without a restart; when a fetch
// fails the last good set keeps serving.
type JWKS struct {
	url        string
	client     *http.Client
	ttl        time.Duration
	minRefresh time.Duration
	now        func() time.Time

	mu      sync.Mutex
	keys    []Key
	fetched time.Time
	tried   time.Time
}

// JWKSOption configures NewJWKS.
type JWKSOption func(*JWKS)

// JWKSClient sets the HTTP client. Default: a client with a 10s timeout.
func JWKSClient(c *http.Client) JWKSOption { return func(j *JWKS) { j.client = c } }

// JWKSTTL sets how long a fetched set is used before a refresh. Default 1h.
func JWKSTTL(d time.Duration) JWKSOption { return func(j *JWKS) { j.ttl = d } }

// JWKSMinRefresh sets the least time between fetches triggered by unknown
// kids, so garbage tokens cannot make the app hammer the issuer. Default 30s.
func JWKSMinRefresh(d time.Duration) JWKSOption { return func(j *JWKS) { j.minRefresh = d } }

// JWKSClock overrides the clock for tests.
func JWKSClock(now func() time.Time) JWKSOption { return func(j *JWKS) { j.now = now } }

// NewJWKS returns a JWKS for the URL, which must be https (http is allowed
// for loopback hosts). It does no I/O.
func NewJWKS(rawURL string, opts ...JWKSOption) (*JWKS, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return nil, errors.New("jwt: JWKS URL must be absolute")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, errors.New("jwt: JWKS URL must use https")
	}
	j := &JWKS{url: rawURL, ttl: time.Hour, minRefresh: 30 * time.Second, now: time.Now}
	for _, o := range opts {
		o(j)
	}
	if j.client == nil {
		j.client = &http.Client{Timeout: 10 * time.Second}
	}
	return j, nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Key implements KeySource.
func (j *JWKS) Key(ctx context.Context, kid string, alg Algorithm) (Key, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := j.now()
	find := func() (Key, bool) {
		var cands []Key
		for _, k := range j.keys {
			if k.alg != alg {
				continue
			}
			if kid != "" {
				if k.id == kid {
					return k, true
				}
			} else {
				cands = append(cands, k)
			}
		}
		if kid == "" && len(cands) == 1 {
			return cands[0], true
		}
		return Key{}, false
	}
	stale := j.keys == nil || now.Sub(j.fetched) >= j.ttl
	if !stale {
		if k, ok := find(); ok {
			return k, nil
		}
	}
	if j.tried.IsZero() || now.Sub(j.tried) >= j.minRefresh {
		j.tried = now
		if keys, err := j.fetch(ctx); err == nil {
			j.keys, j.fetched = keys, now
		} else if j.keys == nil {
			return Key{}, fmt.Errorf("jwt: fetch JWKS: %w", err)
		}
	}
	if k, ok := find(); ok {
		return k, nil
	}
	return Key{}, ErrUnknownKey
}

type jwk struct {
	Kty string `json:"kty"`
	Use string `json:"use,omitempty"`
	Kid string `json:"kid,omitempty"`
	Alg string `json:"alg,omitempty"`
	N   string `json:"n,omitempty"`
	E   string `json:"e,omitempty"`
	Crv string `json:"crv,omitempty"`
	X   string `json:"x,omitempty"`
	Y   string `json:"y,omitempty"`
	Pub string `json:"pub,omitempty"`
}

func (j *JWKS) fetch(ctx context.Context) ([]Key, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, j.url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := j.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&set); err != nil {
		return nil, err
	}
	var out []Key
	for _, k := range set.Keys {
		if key, ok := k.key(); ok {
			out = append(out, key)
		}
	}
	return out, nil
}

// ParseJWK converts one JSON Web Key into a verification Key. It supports
// RSA, P-256 EC, Ed25519 and ML-DSA ("AKP") keys and skips encryption keys.
// An AKP key must name its algorithm.
func ParseJWK(raw []byte) (Key, error) {
	var k jwk
	if err := json.Unmarshal(raw, &k); err != nil {
		return Key{}, err
	}
	key, ok := k.key()
	if !ok {
		return Key{}, errors.New("jwt: unsupported or invalid JWK")
	}
	return key, nil
}

func (k jwk) key() (Key, bool) {
	if k.Use != "" && k.Use != "sig" {
		return Key{}, false
	}
	switch k.Kty {
	case "RSA":
		n, err1 := unb64(k.N)
		e, err2 := unb64(k.E)
		if err1 != nil || err2 != nil || len(e) == 0 || len(e) > 4 {
			return Key{}, false
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n)}
		for _, b := range e {
			pub.E = pub.E<<8 | int(b)
		}
		if k.Alg != "" && k.Alg != string(RS256) {
			return Key{}, false
		}
		key, err := RSAPublicKey(k.Kid, pub)
		return key, err == nil
	case "EC":
		if k.Crv != "P-256" || (k.Alg != "" && k.Alg != string(ES256)) {
			return Key{}, false
		}
		x, err1 := unb64(k.X)
		y, err2 := unb64(k.Y)
		if err1 != nil || err2 != nil || len(x) != 32 || len(y) != 32 {
			return Key{}, false
		}
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
		if err != nil {
			return Key{}, false
		}
		key, err := ECDSAPublicKey(k.Kid, pub)
		return key, err == nil
	case "OKP":
		if k.Crv != "Ed25519" || (k.Alg != "" && k.Alg != string(EdDSA) && k.Alg != "Ed25519") {
			return Key{}, false
		}
		x, err := unb64(k.X)
		if err != nil {
			return Key{}, false
		}
		key, err := Ed25519PublicKey(k.Kid, ed25519.PublicKey(x))
		return key, err == nil
	case "AKP":
		params, ok := mldsaParameters(Algorithm(k.Alg))
		if !ok || k.Pub == "" {
			return Key{}, false
		}
		raw, err := unb64(k.Pub)
		if err != nil {
			return Key{}, false
		}
		pub, err := mldsa.NewPublicKey(params, raw)
		if err != nil {
			return Key{}, false
		}
		key, err := MLDSAPublicKey(k.Kid, pub)
		return key, err == nil
	}
	return Key{}, false
}

// PublicJWK returns the key's public half as a JSON Web Key with use "sig",
// its kid and its alg. ML-DSA keys use kty "AKP" with the encoded public key
// in "pub". HS256 keys have no public half and return an error.
func (k Key) PublicJWK() ([]byte, error) {
	j, err := k.publicJWK()
	if err != nil {
		return nil, err
	}
	return json.Marshal(j)
}

// MarshalJWKS returns a JSON Web Key Set of the public halves of keys, for
// serving at a jwks_uri.
func MarshalJWKS(keys ...Key) ([]byte, error) {
	set := struct {
		Keys []jwk `json:"keys"`
	}{Keys: make([]jwk, 0, len(keys))}
	for _, k := range keys {
		j, err := k.publicJWK()
		if err != nil {
			return nil, err
		}
		set.Keys = append(set.Keys, j)
	}
	return json.Marshal(set)
}

func (k Key) publicJWK() (jwk, error) {
	out := jwk{Use: "sig", Kid: k.id, Alg: string(k.alg)}
	switch pub := k.public.(type) {
	case *rsa.PublicKey:
		out.Kty, out.N, out.E = "RSA", b64(pub.N.Bytes()), b64(big.NewInt(int64(pub.E)).Bytes())
	case *ecdsa.PublicKey:
		b, err := pub.Bytes()
		if err != nil {
			return jwk{}, err
		}
		out.Kty, out.Crv, out.X, out.Y = "EC", "P-256", b64(b[1:33]), b64(b[33:])
	case ed25519.PublicKey:
		out.Kty, out.Crv, out.X = "OKP", "Ed25519", b64(pub)
	case *mldsa.PublicKey:
		out.Kty, out.Pub = "AKP", b64(pub.Bytes())
	default:
		return jwk{}, fmt.Errorf("jwt: %s key %q has no public JWK", k.alg, k.id)
	}
	return out, nil
}
