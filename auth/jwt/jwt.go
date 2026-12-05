// Package jwt signs and verifies JSON Web Tokens with HS256, RS256, ES256,
// EdDSA and the post-quantum ML-DSA-44, ML-DSA-65 and ML-DSA-87, fetches and rotates JWKS keys, issues access and refresh token
// pairs, and provides bearer-token HTTP middleware. It depends only on the
// standard library.
//
// Verification never trusts the token's own "alg": a key is bound to one
// algorithm, and a token whose header names another is rejected, which rules
// out "none" and key-confusion attacks.
package jwt

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// Algorithm is a JWS signature algorithm name.
type Algorithm string

// Supported algorithms.
const (
	HS256 Algorithm = "HS256"
	RS256 Algorithm = "RS256"
	ES256 Algorithm = "ES256"
	EdDSA Algorithm = "EdDSA"
	// MLDSA44, MLDSA65 and MLDSA87 are the FIPS 204 ML-DSA parameter sets,
	// named as in the IETF JOSE ML-DSA draft. The JWS signing input is
	// signed directly, with an empty context.
	MLDSA44 Algorithm = "ML-DSA-44"
	MLDSA65 Algorithm = "ML-DSA-65"
	MLDSA87 Algorithm = "ML-DSA-87"
)

// MinHMACKeyLen is the shortest accepted HS256 secret.
const MinHMACKeyLen = 32

var (
	// ErrInvalidToken wraps every verification failure.
	ErrInvalidToken = errors.New("jwt: invalid token")
	// ErrExpired means the token's exp has passed.
	ErrExpired = errors.New("jwt: token expired")
	// ErrUnknownKey means no key matches the token's kid and algorithm.
	ErrUnknownKey = errors.New("jwt: unknown signing key")
)

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidToken, fmt.Sprintf(format, args...))
}

// Key is a signing or verification key bound to one algorithm and an
// optional key ID.
type Key struct {
	id     string
	alg    Algorithm
	secret []byte
	signer crypto.Signer
	public crypto.PublicKey
}

// ID returns the key ID.
func (k Key) ID() string { return k.id }

// Algorithm returns the key's algorithm.
func (k Key) Algorithm() Algorithm { return k.alg }

// CanSign reports whether the key holds private material.
func (k Key) CanSign() bool { return k.secret != nil || k.signer != nil }

// HMACKey returns an HS256 key. The secret must be at least MinHMACKeyLen
// bytes.
func HMACKey(kid string, secret []byte) (Key, error) {
	if len(secret) < MinHMACKeyLen {
		return Key{}, fmt.Errorf("jwt: HS256 secret must be at least %d bytes", MinHMACKeyLen)
	}
	return Key{id: kid, alg: HS256, secret: append([]byte(nil), secret...)}, nil
}

// RSAKey returns an RS256 key that signs and verifies. The modulus must be
// at least 2048 bits.
func RSAKey(kid string, priv *rsa.PrivateKey) (Key, error) {
	if priv == nil || priv.N.BitLen() < 2048 {
		return Key{}, errors.New("jwt: RSA key must be at least 2048 bits")
	}
	return Key{id: kid, alg: RS256, signer: priv, public: &priv.PublicKey}, nil
}

// RSAPublicKey returns an RS256 verification key.
func RSAPublicKey(kid string, pub *rsa.PublicKey) (Key, error) {
	if pub == nil || pub.N.BitLen() < 2048 {
		return Key{}, errors.New("jwt: RSA key must be at least 2048 bits")
	}
	return Key{id: kid, alg: RS256, public: pub}, nil
}

// ECDSAKey returns an ES256 key that signs and verifies. The curve must be
// P-256.
func ECDSAKey(kid string, priv *ecdsa.PrivateKey) (Key, error) {
	if priv == nil || priv.Curve != elliptic.P256() {
		return Key{}, errors.New("jwt: ES256 needs a P-256 key")
	}
	return Key{id: kid, alg: ES256, signer: priv, public: &priv.PublicKey}, nil
}

// ECDSAPublicKey returns an ES256 verification key.
func ECDSAPublicKey(kid string, pub *ecdsa.PublicKey) (Key, error) {
	if pub == nil || pub.Curve != elliptic.P256() {
		return Key{}, errors.New("jwt: ES256 needs a P-256 key")
	}
	return Key{id: kid, alg: ES256, public: pub}, nil
}

// Ed25519Key returns an EdDSA key that signs and verifies.
func Ed25519Key(kid string, priv ed25519.PrivateKey) (Key, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return Key{}, errors.New("jwt: bad Ed25519 private key")
	}
	return Key{id: kid, alg: EdDSA, signer: priv, public: priv.Public()}, nil
}

// Ed25519PublicKey returns an EdDSA verification key.
func Ed25519PublicKey(kid string, pub ed25519.PublicKey) (Key, error) {
	if len(pub) != ed25519.PublicKeySize {
		return Key{}, errors.New("jwt: bad Ed25519 public key")
	}
	return Key{id: kid, alg: EdDSA, public: pub}, nil
}

// MLDSAKey returns an ML-DSA key that signs and verifies. Its algorithm is
// MLDSA44, MLDSA65 or MLDSA87, from the key's parameter set.
func MLDSAKey(kid string, priv *mldsa.PrivateKey) (Key, error) {
	if priv == nil {
		return Key{}, errors.New("jwt: nil ML-DSA private key")
	}
	pub := priv.PublicKey()
	alg, ok := mldsaAlgorithm(pub.Parameters())
	if !ok {
		return Key{}, errors.New("jwt: unsupported ML-DSA parameter set")
	}
	return Key{id: kid, alg: alg, signer: priv, public: pub}, nil
}

// MLDSAPublicKey returns an ML-DSA verification key. Its algorithm is
// MLDSA44, MLDSA65 or MLDSA87, from the key's parameter set.
func MLDSAPublicKey(kid string, pub *mldsa.PublicKey) (Key, error) {
	if pub == nil {
		return Key{}, errors.New("jwt: nil ML-DSA public key")
	}
	alg, ok := mldsaAlgorithm(pub.Parameters())
	if !ok {
		return Key{}, errors.New("jwt: unsupported ML-DSA parameter set")
	}
	return Key{id: kid, alg: alg, public: pub}, nil
}

func mldsaAlgorithm(p mldsa.Parameters) (Algorithm, bool) {
	switch p {
	case mldsa.MLDSA44():
		return MLDSA44, true
	case mldsa.MLDSA65():
		return MLDSA65, true
	case mldsa.MLDSA87():
		return MLDSA87, true
	}
	return "", false
}

func mldsaParameters(a Algorithm) (mldsa.Parameters, bool) {
	switch a {
	case MLDSA44:
		return mldsa.MLDSA44(), true
	case MLDSA65:
		return mldsa.MLDSA65(), true
	case MLDSA87:
		return mldsa.MLDSA87(), true
	}
	return mldsa.Parameters{}, false
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func unb64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// Claims are the claims of a token. Registered claims have fields; any other
// claim is in Extra.
type Claims struct {
	Issuer    string
	Subject   string
	Audience  []string
	Expiry    time.Time
	NotBefore time.Time
	IssuedAt  time.Time
	ID        string
	Extra     map[string]any
}

// Get returns a claim by name, registered or extra.
func (c Claims) Get(name string) (any, bool) {
	switch name {
	case "iss":
		return c.Issuer, c.Issuer != ""
	case "sub":
		return c.Subject, c.Subject != ""
	case "jti":
		return c.ID, c.ID != ""
	}
	v, ok := c.Extra[name]
	return v, ok
}

// String returns a string claim, or "".
func (c Claims) String(name string) string {
	v, _ := c.Get(name)
	s, _ := v.(string)
	return s
}

// HasAudience reports whether aud is among the token's audiences.
func (c Claims) HasAudience(aud string) bool {
	for _, a := range c.Audience {
		if a == aud {
			return true
		}
	}
	return false
}

var registered = map[string]bool{"iss": true, "sub": true, "aud": true, "exp": true, "nbf": true, "iat": true, "jti": true}

// MarshalJSON writes registered claims with NumericDate times, then extras.
func (c Claims) MarshalJSON() ([]byte, error) {
	m := map[string]any{}
	for k, v := range c.Extra {
		if !registered[k] {
			m[k] = v
		}
	}
	if c.Issuer != "" {
		m["iss"] = c.Issuer
	}
	if c.Subject != "" {
		m["sub"] = c.Subject
	}
	switch len(c.Audience) {
	case 0:
	case 1:
		m["aud"] = c.Audience[0]
	default:
		m["aud"] = c.Audience
	}
	if !c.Expiry.IsZero() {
		m["exp"] = c.Expiry.Unix()
	}
	if !c.NotBefore.IsZero() {
		m["nbf"] = c.NotBefore.Unix()
	}
	if !c.IssuedAt.IsZero() {
		m["iat"] = c.IssuedAt.Unix()
	}
	if c.ID != "" {
		m["jti"] = c.ID
	}
	return json.Marshal(m)
}

// UnmarshalJSON reads registered and extra claims.
func (c *Claims) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return err
	}
	*c = Claims{}
	for k, v := range m {
		switch k {
		case "iss":
			c.Issuer, _ = v.(string)
		case "sub":
			c.Subject, _ = v.(string)
		case "jti":
			c.ID, _ = v.(string)
		case "aud":
			switch a := v.(type) {
			case string:
				c.Audience = []string{a}
			case []any:
				for _, x := range a {
					s, ok := x.(string)
					if !ok {
						return errors.New("aud must be strings")
					}
					c.Audience = append(c.Audience, s)
				}
			default:
				return errors.New("aud must be a string or array")
			}
		case "exp", "nbf", "iat":
			n, ok := v.(json.Number)
			if !ok {
				return fmt.Errorf("%s must be a number", k)
			}
			f, err := n.Float64()
			if err != nil {
				return fmt.Errorf("%s must be a number", k)
			}
			t := time.Unix(int64(f), 0).UTC()
			switch k {
			case "exp":
				c.Expiry = t
			case "nbf":
				c.NotBefore = t
			default:
				c.IssuedAt = t
			}
		default:
			if c.Extra == nil {
				c.Extra = map[string]any{}
			}
			if n, ok := v.(json.Number); ok {
				if i, err := n.Int64(); err == nil {
					c.Extra[k] = i
					continue
				}
				if f, err := n.Float64(); err == nil {
					c.Extra[k] = f
					continue
				}
			}
			c.Extra[k] = v
		}
	}
	return nil
}

type header struct {
	Alg string `json:"alg"`
	Typ string `json:"typ,omitempty"`
	Kid string `json:"kid,omitempty"`
}

// Sign returns the compact JWT for claims, signed with key.
func Sign(claims Claims, key Key) (string, error) {
	if !key.CanSign() {
		return "", errors.New("jwt: key cannot sign")
	}
	hb, err := json.Marshal(header{Alg: string(key.alg), Typ: "JWT", Kid: key.id})
	if err != nil {
		return "", err
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signing := b64(hb) + "." + b64(cb)
	sig, err := key.sign([]byte(signing))
	if err != nil {
		return "", err
	}
	return signing + "." + b64(sig), nil
}

func (k Key) sign(msg []byte) ([]byte, error) {
	switch k.alg {
	case HS256:
		m := hmac.New(sha256.New, k.secret)
		m.Write(msg)
		return m.Sum(nil), nil
	case RS256:
		h := sha256.Sum256(msg)
		return k.signer.Sign(rand.Reader, h[:], crypto.SHA256)
	case ES256:
		h := sha256.Sum256(msg)
		priv := k.signer.(*ecdsa.PrivateKey)
		r, s, err := ecdsa.Sign(rand.Reader, priv, h[:])
		if err != nil {
			return nil, err
		}
		out := make([]byte, 64)
		r.FillBytes(out[:32])
		s.FillBytes(out[32:])
		return out, nil
	case EdDSA, MLDSA44, MLDSA65, MLDSA87:
		return k.signer.Sign(rand.Reader, msg, crypto.Hash(0))
	}
	return nil, fmt.Errorf("jwt: unsupported algorithm %q", k.alg)
}

func (k Key) verify(msg, sig []byte) bool {
	switch k.alg {
	case HS256:
		m := hmac.New(sha256.New, k.secret)
		m.Write(msg)
		return hmac.Equal(m.Sum(nil), sig)
	case RS256:
		pub, ok := k.public.(*rsa.PublicKey)
		if !ok {
			return false
		}
		h := sha256.Sum256(msg)
		return rsa.VerifyPKCS1v15(pub, crypto.SHA256, h[:], sig) == nil
	case ES256:
		pub, ok := k.public.(*ecdsa.PublicKey)
		if !ok || len(sig) != 64 {
			return false
		}
		h := sha256.Sum256(msg)
		return ecdsa.Verify(pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
	case EdDSA:
		pub, ok := k.public.(ed25519.PublicKey)
		return ok && ed25519.Verify(pub, msg, sig)
	case MLDSA44, MLDSA65, MLDSA87:
		pub, ok := k.public.(*mldsa.PublicKey)
		if !ok {
			return false
		}
		want, _ := mldsaParameters(k.alg)
		return pub.Parameters() == want && mldsa.Verify(pub, msg, sig, nil) == nil
	}
	return false
}
