package oidc

import (
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/auth"
)

func newMLDSAKey(t *testing.T, kid, alg string) testKey {
	t.Helper()
	params, ok := mldsaParams(alg)
	if !ok {
		t.Fatalf("unknown alg %q", alg)
	}
	k, err := mldsa.GenerateKey(params)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{kid: kid, alg: alg, mldsa: k}
}

var mldsaAlgs = []string{"ML-DSA-44", "ML-DSA-65", "ML-DSA-87"}

func TestHappyPathMLDSA(t *testing.T) {
	for _, alg := range mldsaAlgs {
		t.Run(alg, func(t *testing.T) {
			h := newHarness(t, newMLDSAKey(t, "pq-1", alg))
			sub, err := h.authenticate(h.fullLogin())
			if err != nil || sub != "user-123" {
				t.Fatalf("Authenticate = %q, %v", sub, err)
			}

			b := newBearer(t, h)
			sess, err := b.AuthenticateSession(bearerReq(h.accessToken(nil)))
			if err != nil || sess.Subject != "user-123" {
				t.Fatalf("bearer session = %+v, %v", sess, err)
			}
			tok := h.accessToken(nil)
			i := strings.LastIndexByte(tok, '.')
			sig, _ := decodeSegment(tok[i+1:])
			sig[0] ^= 1
			if _, err := b.AuthenticateSession(bearerReq(tok[:i+1] + b64(sig))); !errors.Is(err, auth.ErrUnauthenticated) {
				t.Fatalf("tampered bearer token: %v", err)
			}
		})
	}
}

func TestCallbackRejectsBadMLDSAIDToken(t *testing.T) {
	pq65 := newMLDSAKey(t, "pq-65", "ML-DSA-65")
	pq87 := newMLDSAKey(t, "pq-87", "ML-DSA-87")
	pub65 := b64(pq65.mldsa.PublicKey().Bytes())
	relabel := func(hdr string, k testKey) func(string) string {
		return func(tok string) string {
			parts := strings.Split(tok, ".")
			in := b64([]byte(hdr)) + "." + parts[1]
			return in + "." + b64(k.sign(t, in))
		}
	}
	cases := []struct {
		name      string
		signer    testKey
		published []testKey
		tamper    func(string) string
		contains  string
	}{
		{name: "tampered signature", signer: pq65, tamper: func(tok string) string {
			i := strings.LastIndexByte(tok, '.')
			sig, _ := decodeSegment(tok[i+1:])
			sig[len(sig)/2] ^= 1
			return tok[:i+1] + b64(sig)
		}, contains: "bad signature"},
		{name: "truncated signature", signer: pq65, tamper: func(tok string) string {
			i := strings.LastIndexByte(tok, '.')
			sig, _ := decodeSegment(tok[i+1:])
			return tok[:i+1] + b64(sig[:len(sig)-1])
		}, contains: "bad signature"},
		{name: "tampered payload", signer: pq65, tamper: func(tok string) string {
			parts := strings.Split(tok, ".")
			pb, _ := decodeSegment(parts[1])
			pb = []byte(strings.Replace(string(pb), "user-123", "admin-01", 1))
			return parts[0] + "." + b64(pb) + "." + parts[2]
		}, contains: "bad signature"},
		{name: "65 key kid under an 87 header", signer: pq65, tamper: relabel(`{"alg":"ML-DSA-87","kid":"pq-65"}`, pq65), contains: "unknown key"},
		{name: "87 signature under a 65 header", signer: pq87, published: []testKey{pq65, pq87},
			tamper: relabel(`{"alg":"ML-DSA-65","kid":"pq-65"}`, pq87), contains: "bad signature"},
		{name: "JWK alg does not fit pub", signer: pq65,
			published: []testKey{{published: map[string]string{"kty": "AKP", "kid": "pq-65", "alg": "ML-DSA-87", "pub": pub65}}},
			contains:  "unknown key"},
		{name: "JWK without pub", signer: pq65,
			published: []testKey{{published: map[string]string{"kty": "AKP", "kid": "pq-65", "alg": "ML-DSA-65"}}},
			contains:  "unknown key"},
		{name: "JWK with short pub", signer: pq65,
			published: []testKey{{published: map[string]string{"kty": "AKP", "kid": "pq-65", "alg": "ML-DSA-65", "pub": pub65[:100]}}},
			contains:  "unknown key"},
		{name: "JWK with unknown alg", signer: pq65,
			published: []testKey{{published: map[string]string{"kty": "AKP", "kid": "pq-65", "alg": "ML-DSA-99", "pub": pub65}}},
			contains:  "unknown key"},
		{name: "JWK without alg", signer: pq65,
			published: []testKey{{published: map[string]string{"kty": "AKP", "kid": "pq-65", "pub": pub65}}},
			contains:  "unknown key"},
		{name: "alg none", signer: pq65, tamper: func(tok string) string {
			return b64([]byte(`{"alg":"none","kid":"pq-65"}`)) + "." + strings.Split(tok, ".")[1] + "."
		}, contains: `alg "none"`},
		{name: "HS256 with the ML-DSA public key", signer: pq65, tamper: func(tok string) string {
			parts := strings.Split(tok, ".")
			hdr := b64([]byte(`{"alg":"HS256","kid":"pq-65"}`))
			m := hmac.New(sha256.New, pq65.mldsa.PublicKey().Bytes())
			m.Write([]byte(hdr + "." + parts[1]))
			return hdr + "." + parts[1] + "." + b64(m.Sum(nil))
		}, contains: `alg "HS256"`},
		{name: "EdDSA header", signer: pq65, tamper: func(tok string) string {
			parts := strings.Split(tok, ".")
			return b64([]byte(`{"alg":"EdDSA","kid":"pq-65"}`)) + "." + parts[1] + "." + parts[2]
		}, contains: `alg "EdDSA"`},
		{name: "ES256 header on an ML-DSA kid", signer: pq65, tamper: func(tok string) string {
			parts := strings.Split(tok, ".")
			return b64([]byte(`{"alg":"ES256","kid":"pq-65"}`)) + "." + parts[1] + "." + parts[2]
		}, contains: "unknown key"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.signer)
			if tc.published != nil {
				h.idp.setSigner(tc.signer, tc.published...)
			}
			h.idp.tamper = tc.tamper
			flow, authURL := h.login("")
			h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, tc.contains)
		})
	}
}

func TestParseAKPJWK(t *testing.T) {
	for _, alg := range mldsaAlgs {
		k := newMLDSAKey(t, "pq", alg)
		r := rawJWK{Kty: "AKP", Alg: alg, Use: "sig", Pub: b64(k.mldsa.PublicKey().Bytes())}
		got, ok := r.parse()
		if !ok || got.alg != alg || !got.mldsa.Equal(k.mldsa.PublicKey()) {
			t.Fatalf("%s: %+v %v", alg, got, ok)
		}
		r.Use = "enc"
		if _, ok := r.parse(); ok {
			t.Fatalf("%s: encryption key accepted", alg)
		}
	}
}
