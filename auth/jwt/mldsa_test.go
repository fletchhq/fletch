package jwt

import (
	"context"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

type mldsaCase struct {
	alg    Algorithm
	params mldsa.Parameters
}

var mldsaCases = []mldsaCase{
	{MLDSA44, mldsa.MLDSA44()},
	{MLDSA65, mldsa.MLDSA65()},
	{MLDSA87, mldsa.MLDSA87()},
}

func newMLDSA(t *testing.T, kid string, p mldsa.Parameters) (Key, *mldsa.PrivateKey) {
	t.Helper()
	priv, err := mldsa.GenerateKey(p)
	if err != nil {
		t.Fatal(err)
	}
	k, err := MLDSAKey(kid, priv)
	if err != nil {
		t.Fatal(err)
	}
	return k, priv
}

func resign(t *testing.T, tok string, header map[string]any, key Key) string {
	t.Helper()
	hb, _ := json.Marshal(header)
	in := b64(hb) + "." + strings.Split(tok, ".")[1]
	sig, err := key.sign([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	return in + "." + b64(sig)
}

func TestMLDSASignVerify(t *testing.T) {
	ctx := context.Background()
	for _, tc := range mldsaCases {
		t.Run(string(tc.alg), func(t *testing.T) {
			key, priv := newMLDSA(t, "pq", tc.params)
			if key.Algorithm() != tc.alg || !key.CanSign() {
				t.Fatalf("alg %q canSign %v", key.Algorithm(), key.CanSign())
			}
			tok, err := Sign(goodClaims(), key)
			if err != nil {
				t.Fatal(err)
			}
			pub, err := MLDSAPublicKey("pq", priv.PublicKey())
			if err != nil {
				t.Fatal(err)
			}
			if pub.CanSign() {
				t.Fatal("a public key must not sign")
			}
			for _, k := range []Key{key, pub} {
				c, err := (&Verifier{Keys: Keys{k}, Issuer: "https://iss", Audience: "api", Now: clock}).Verify(ctx, tok)
				if err != nil || c.Subject != "u1" || c.String("role") != "admin" {
					t.Fatalf("%+v %v", c, err)
				}
			}
			sigLen := len(strings.Split(tok, ".")[2])
			if want := base64.RawURLEncoding.EncodedLen(tc.params.SignatureSize()); sigLen != want {
				t.Fatalf("signature segment %d chars, want %d", sigLen, want)
			}

			v := &Verifier{Keys: Keys{pub}, Now: clock}
			parts := strings.Split(tok, ".")
			sig, _ := unb64(parts[2])
			sig[len(sig)/2] ^= 1
			if _, err := v.Verify(ctx, parts[0]+"."+parts[1]+"."+b64(sig)); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("tampered signature: %v", err)
			}
			evil := b64(mustJSON(map[string]any{"sub": "admin", "exp": now0.Unix() + 3600}))
			if _, err := v.Verify(ctx, parts[0]+"."+evil+"."+parts[2]); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("tampered payload: %v", err)
			}
		})
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func TestMLDSAParameterMismatch(t *testing.T) {
	ctx := context.Background()
	k65, p65 := newMLDSA(t, "pq", mldsa.MLDSA65())
	k87, p87 := newMLDSA(t, "pq", mldsa.MLDSA87())
	pub65, _ := MLDSAPublicKey("pq", p65.PublicKey())
	pub87, _ := MLDSAPublicKey("pq", p87.PublicKey())

	// A 65 token relabelled as 87, checked by an 87 key, and the reverse.
	tok65, _ := Sign(goodClaims(), k65)
	as87 := resign(t, tok65, map[string]any{"alg": "ML-DSA-87", "kid": "pq"}, k65)
	if _, err := (&Verifier{Keys: Keys{pub87}, Now: clock}).Verify(ctx, as87); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("ML-DSA-65 signature under an ML-DSA-87 header: %v", err)
	}
	tok87, _ := Sign(goodClaims(), k87)
	as65 := resign(t, tok87, map[string]any{"alg": "ML-DSA-65", "kid": "pq"}, k87)
	if _, err := (&Verifier{Keys: Keys{pub65}, Now: clock}).Verify(ctx, as65); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("ML-DSA-87 signature under an ML-DSA-65 header: %v", err)
	}
	// The key lookup is by alg, so a 65 key never verifies an 87 token.
	if _, err := (&Verifier{Keys: Keys{pub65}, Now: clock}).Verify(ctx, tok87); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("ML-DSA-65 key verified an ML-DSA-87 token: %v", err)
	}
	// A key forced to claim another parameter set still fails closed.
	forced := pub65
	forced.alg = MLDSA87
	if forced.verify([]byte("x"), make([]byte, mldsa.MLDSA87SignatureSize)) {
		t.Fatal("parameter set mismatch verified")
	}
}

func TestMLDSAAlgorithmConfusion(t *testing.T) {
	ctx := context.Background()
	key, priv := newMLDSA(t, "pq", mldsa.MLDSA44())
	pub, _ := MLDSAPublicKey("pq", priv.PublicKey())
	v := &Verifier{Keys: Keys{pub}, Now: clock}
	tok, _ := Sign(goodClaims(), key)
	parts := strings.Split(tok, ".")

	none := b64([]byte(`{"alg":"none","kid":"pq"}`)) + "." + parts[1] + "."
	if _, err := v.Verify(ctx, none); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("alg none: %v", err)
	}
	hs := b64([]byte(`{"alg":"HS256","kid":"pq"}`))
	m := hmac.New(sha256.New, priv.PublicKey().Bytes())
	m.Write([]byte(hs + "." + parts[1]))
	if _, err := v.Verify(ctx, hs+"."+parts[1]+"."+b64(m.Sum(nil))); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("HS256 with the ML-DSA public key: %v", err)
	}
	ed := b64([]byte(`{"alg":"EdDSA","kid":"pq"}`)) + "." + parts[1] + "." + parts[2]
	if _, err := v.Verify(ctx, ed); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("EdDSA header on an ML-DSA signature: %v", err)
	}
	restricted := &Verifier{Keys: Keys{pub}, Algorithms: []Algorithm{EdDSA}, Now: clock}
	if _, err := restricted.Verify(ctx, tok); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("ML-DSA outside Algorithms: %v", err)
	}
}

func TestMLDSAConstructorsRejectNil(t *testing.T) {
	if _, err := MLDSAKey("k", nil); err == nil {
		t.Fatal("nil private key accepted")
	}
	if _, err := MLDSAPublicKey("k", nil); err == nil {
		t.Fatal("nil public key accepted")
	}
}

func TestAKPJWKRoundTrip(t *testing.T) {
	ctx := context.Background()
	ks := newKeys(t)
	var pq []Key
	for _, tc := range mldsaCases {
		k, _ := newMLDSA(t, "pq-"+string(tc.alg), tc.params)
		pq = append(pq, k)

		raw, err := k.PublicJWK()
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]string
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatal(err)
		}
		if m["kty"] != "AKP" || m["alg"] != string(tc.alg) || m["use"] != "sig" || m["kid"] != k.ID() || strings.Contains(m["pub"], "=") {
			t.Fatalf("%s: %s", tc.alg, raw)
		}
		if len(m) != 5 {
			t.Fatalf("%s: unexpected members in %s", tc.alg, raw)
		}
		parsed, err := ParseJWK(raw)
		if err != nil || parsed.Algorithm() != tc.alg || parsed.ID() != k.ID() || parsed.CanSign() {
			t.Fatalf("%s: %+v %v", tc.alg, parsed, err)
		}
	}

	set, err := MarshalJWKS(append([]Key{ks.rs, ks.es, ks.ed}, pq...)...)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Keys []map[string]any `json:"keys"`
	}
	if err := json.Unmarshal(set, &doc); err != nil || len(doc.Keys) != 6 {
		t.Fatalf("%s %v", set, err)
	}
	srv := newJWKSServer(t, doc.Keys...)
	j, err := NewJWKS(srv.srv.URL, JWKSClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	v := &Verifier{Keys: j, Now: clock}
	for _, k := range append([]Key{ks.rs, ks.es, ks.ed}, pq...) {
		tok, _ := Sign(goodClaims(), k)
		if _, err := v.Verify(ctx, tok); err != nil {
			t.Fatalf("%s via served JWKS: %v", k.Algorithm(), err)
		}
	}

	if _, err := ks.hs.PublicJWK(); err == nil {
		t.Fatal("HS256 key produced a public JWK")
	}
	if _, err := MarshalJWKS(ks.rs, ks.hs); err == nil {
		t.Fatal("MarshalJWKS accepted an HS256 key")
	}
}

func TestParseJWKRejectsBadAKP(t *testing.T) {
	_, priv := newMLDSA(t, "pq", mldsa.MLDSA65())
	pub := b64(priv.PublicKey().Bytes())
	akp := func(m map[string]any) []byte {
		base := map[string]any{"kty": "AKP", "alg": "ML-DSA-65", "pub": pub, "kid": "pq"}
		for k, v := range m {
			if v == nil {
				delete(base, k)
			} else {
				base[k] = v
			}
		}
		return mustJSON(base)
	}
	if _, err := ParseJWK(akp(nil)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string][]byte{
		"missing pub":       akp(map[string]any{"pub": nil}),
		"empty pub":         akp(map[string]any{"pub": ""}),
		"short pub":         akp(map[string]any{"pub": pub[:len(pub)-8]}),
		"long pub":          akp(map[string]any{"pub": pub + "AAAA"}),
		"pub for 87 as 65":  akp(map[string]any{"alg": "ML-DSA-87"}),
		"bad base64":        akp(map[string]any{"pub": "!!" + pub[2:]}),
		"missing alg":       akp(map[string]any{"alg": nil}),
		"unknown alg":       akp(map[string]any{"alg": "ML-DSA-99"}),
		"EdDSA alg":         akp(map[string]any{"alg": "EdDSA"}),
		"encryption use":    akp(map[string]any{"use": "enc"}),
		"wrong kty for alg": akp(map[string]any{"kty": "OKP"}),
	} {
		if _, err := ParseJWK(raw); err == nil {
			t.Errorf("%s: accepted %s", name, raw)
		}
	}
}
