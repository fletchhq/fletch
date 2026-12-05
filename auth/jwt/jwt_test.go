package jwt

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

var now0 = time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)

func clock() time.Time { return now0 }

type keyset struct {
	hs      Key
	rs      Key
	es      Key
	ed      Key
	rsaPriv *rsa.PrivateKey
	ecPriv  *ecdsa.PrivateKey
	edPriv  ed25519.PrivateKey
}

func newKeys(t *testing.T) keyset {
	t.Helper()
	var k keyset
	var err error
	if k.hs, err = HMACKey("hs", []byte(strings.Repeat("s", 32))); err != nil {
		t.Fatal(err)
	}
	if k.rsaPriv, err = rsa.GenerateKey(rand.Reader, 2048); err != nil {
		t.Fatal(err)
	}
	if k.rs, err = RSAKey("rs", k.rsaPriv); err != nil {
		t.Fatal(err)
	}
	if k.ecPriv, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
		t.Fatal(err)
	}
	if k.es, err = ECDSAKey("es", k.ecPriv); err != nil {
		t.Fatal(err)
	}
	_, k.edPriv, _ = ed25519.GenerateKey(rand.Reader)
	if k.ed, err = Ed25519Key("ed", k.edPriv); err != nil {
		t.Fatal(err)
	}
	return k
}

func goodClaims() Claims {
	return Claims{Issuer: "https://iss", Subject: "u1", Audience: []string{"api"}, Expiry: now0.Add(time.Hour), IssuedAt: now0, ID: "j1",
		Extra: map[string]any{"role": "admin", "n": 7}}
}

func TestSignVerifyAllAlgorithms(t *testing.T) {
	ks := newKeys(t)
	for _, key := range []Key{ks.hs, ks.rs, ks.es, ks.ed} {
		tok, err := Sign(goodClaims(), key)
		if err != nil {
			t.Fatalf("%s: %v", key.Algorithm(), err)
		}
		v := &Verifier{Keys: Keys{ks.hs, ks.rs, ks.es, ks.ed}, Issuer: "https://iss", Audience: "api", Now: clock}
		c, err := v.Verify(context.Background(), tok)
		if err != nil {
			t.Fatalf("%s: %v", key.Algorithm(), err)
		}
		if c.Subject != "u1" || c.String("role") != "admin" || c.Extra["n"] != int64(7) || c.ID != "j1" || !c.Expiry.Equal(now0.Add(time.Hour)) {
			t.Fatalf("%s: %+v", key.Algorithm(), c)
		}
	}
}

func TestPublicKeysVerify(t *testing.T) {
	ks := newKeys(t)
	rpub, _ := RSAPublicKey("rs", &ks.rsaPriv.PublicKey)
	epub, _ := ECDSAPublicKey("es", &ks.ecPriv.PublicKey)
	dpub, _ := Ed25519PublicKey("ed", ks.edPriv.Public().(ed25519.PublicKey))
	for _, pair := range [][2]Key{{ks.rs, rpub}, {ks.es, epub}, {ks.ed, dpub}} {
		tok, _ := Sign(goodClaims(), pair[0])
		if _, err := (&Verifier{Keys: Keys{pair[1]}, Now: clock}).Verify(context.Background(), tok); err != nil {
			t.Fatalf("%s: %v", pair[0].Algorithm(), err)
		}
		if _, err := Sign(goodClaims(), pair[1]); err == nil {
			t.Fatal("a public key must not sign")
		}
	}
}

func forge(header, payload map[string]any, sig string) string {
	e := func(v map[string]any) string { b, _ := json.Marshal(v); return base64.RawURLEncoding.EncodeToString(b) }
	return e(header) + "." + e(payload) + "." + sig
}

func TestRejectsAttacks(t *testing.T) {
	ks := newKeys(t)
	ctx := context.Background()
	v := &Verifier{Keys: Keys{ks.hs, ks.rs}, Now: clock}
	payload := map[string]any{"sub": "admin", "exp": now0.Add(time.Hour).Unix()}

	if _, err := v.Verify(ctx, forge(map[string]any{"alg": "none"}, payload, "")); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("alg none: %v", err)
	}
	if _, err := v.Verify(ctx, forge(map[string]any{"alg": "NONE"}, payload, "")); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("alg NONE: %v", err)
	}
	// Algorithm confusion: an HS256 token signed with the RSA public key bytes.
	pubDER := ks.rsaPriv.PublicKey.N.Bytes()
	confusion, _ := HMACKey("rs", append(pubDER, make([]byte, 0)...))
	tok, _ := Sign(Claims{Subject: "admin", Expiry: now0.Add(time.Hour)}, confusion)
	if _, err := v.Verify(ctx, tok); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("alg confusion: %v", err)
	}
	// Tampering.
	good, _ := Sign(goodClaims(), ks.hs)
	parts := strings.Split(good, ".")
	evil := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"admin","exp":` + fmt.Sprint(now0.Add(time.Hour).Unix()) + `}`))
	if _, err := v.Verify(ctx, parts[0]+"."+evil+"."+parts[2]); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("tampered: %v", err)
	}
	for _, bad := range []string{"", "a.b", "a.b.c.d", "!!.!!.!!", parts[0] + "." + parts[1] + "."} {
		if _, err := v.Verify(ctx, bad); !errors.Is(err, ErrInvalidToken) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	// A restricted algorithm list.
	r := &Verifier{Keys: Keys{ks.hs, ks.rs}, Algorithms: []Algorithm{RS256}, Now: clock}
	if _, err := r.Verify(ctx, good); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("disallowed alg: %v", err)
	}
	// Unknown kid.
	other, _ := HMACKey("other", []byte(strings.Repeat("o", 32)))
	tok, _ = Sign(goodClaims(), other)
	if _, err := v.Verify(ctx, tok); !errors.Is(err, ErrInvalidToken) || !strings.Contains(err.Error(), "unknown signing key") {
		t.Fatalf("unknown kid: %v", err)
	}
}

func TestClaimChecks(t *testing.T) {
	ks := newKeys(t)
	ctx := context.Background()
	sign := func(mut func(*Claims)) string {
		c := goodClaims()
		mut(&c)
		tok, _ := Sign(c, ks.hs)
		return tok
	}
	v := &Verifier{Keys: Keys{ks.hs}, Issuer: "https://iss", Audience: "api", Now: clock}
	cases := []struct {
		name    string
		tok     string
		wantErr error
	}{
		{"ok", sign(func(*Claims) {}), nil},
		{"expired", sign(func(c *Claims) { c.Expiry = now0.Add(-time.Hour) }), ErrExpired},
		{"within leeway", sign(func(c *Claims) { c.Expiry = now0.Add(-10 * time.Second) }), nil},
		{"no exp", sign(func(c *Claims) { c.Expiry = time.Time{} }), ErrInvalidToken},
		{"not yet valid", sign(func(c *Claims) { c.NotBefore = now0.Add(time.Hour) }), ErrInvalidToken},
		{"future iat", sign(func(c *Claims) { c.IssuedAt = now0.Add(time.Hour) }), ErrInvalidToken},
		{"wrong issuer", sign(func(c *Claims) { c.Issuer = "https://evil" }), ErrInvalidToken},
		{"wrong audience", sign(func(c *Claims) { c.Audience = []string{"other"} }), ErrInvalidToken},
		{"multi audience", sign(func(c *Claims) { c.Audience = []string{"x", "api"} }), nil},
		{"refresh token as access", sign(func(c *Claims) { c.Extra["token_use"] = UseRefresh }), ErrInvalidToken},
	}
	for _, tc := range cases {
		_, err := v.Verify(ctx, tc.tok)
		if tc.wantErr == nil && err != nil || tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
	if _, err := v.Verify(ctx, cases[1].tok); !errors.Is(err, ErrInvalidToken) {
		t.Errorf("an expired token is also an invalid token: %v", err)
	}
}

func TestKeyConstructorsValidate(t *testing.T) {
	if _, err := HMACKey("x", []byte("short")); err == nil {
		t.Error("short HMAC secret accepted")
	}
	small, _ := rsa.GenerateKey(rand.Reader, 1024)
	if _, err := RSAKey("x", small); err == nil {
		t.Error("1024-bit RSA accepted")
	}
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if _, err := ECDSAKey("x", p384); err == nil {
		t.Error("P-384 accepted for ES256")
	}
	if _, err := Ed25519Key("x", nil); err == nil {
		t.Error("nil ed25519 accepted")
	}
}

func TestKeysWithoutKid(t *testing.T) {
	ks := newKeys(t)
	anon, _ := HMACKey("", []byte(strings.Repeat("a", 32)))
	tok, _ := Sign(goodClaims(), anon)
	if _, err := (&Verifier{Keys: Keys{anon}, Now: clock}).Verify(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	other, _ := HMACKey("", []byte(strings.Repeat("b", 32)))
	if _, err := (&Verifier{Keys: Keys{anon, other, ks.rs}, Now: clock}).Verify(context.Background(), tok); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("ambiguous kid-less keys must not guess: %v", err)
	}
}

func TestClaimsJSONShapes(t *testing.T) {
	b, _ := json.Marshal(Claims{Subject: "s", Audience: []string{"a"}, Expiry: now0, Extra: map[string]any{"exp": "ignored", "x": 1}})
	if string(b) != fmt.Sprintf(`{"aud":"a","exp":%d,"sub":"s","x":1}`, now0.Unix()) {
		t.Fatal(string(b))
	}
	var c Claims
	if err := json.Unmarshal([]byte(`{"aud":["a","b"],"exp":1.7e9,"big":12345678901,"f":1.5,"s":"x"}`), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.Audience) != 2 || c.Expiry.Unix() != 1700000000 || c.Extra["big"] != int64(12345678901) || c.Extra["f"] != 1.5 {
		t.Fatalf("%+v", c)
	}
	for _, bad := range []string{`{"aud":5}`, `{"exp":"soon"}`, `{"aud":[1]}`} {
		if err := json.Unmarshal([]byte(bad), &c); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
}

func jwkRSA(kid string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()), "e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())}
}

func jwkEC(kid string, pub *ecdsa.PublicKey) map[string]any {
	b, err := pub.Bytes()
	if err != nil {
		panic(err)
	}
	x, y := b[1:33], b[33:65]
	return map[string]any{"kty": "EC", "crv": "P-256", "kid": kid, "x": base64.RawURLEncoding.EncodeToString(x), "y": base64.RawURLEncoding.EncodeToString(y)}
}

func jwkEd(kid string, pub ed25519.PublicKey) map[string]any {
	return map[string]any{"kty": "OKP", "crv": "Ed25519", "kid": kid, "x": base64.RawURLEncoding.EncodeToString(pub)}
}

type jwksServer struct {
	srv  *httptest.Server
	keys atomic.Value
	hits atomic.Int64
	fail atomic.Bool
}

func newJWKSServer(t *testing.T, keys ...map[string]any) *jwksServer {
	t.Helper()

	s := &jwksServer{}
	s.keys.Store(keys)
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		if s.fail.Load() {
			w.WriteHeader(500)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": s.keys.Load()})
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func TestJWKSVerifiesAndRotates(t *testing.T) {
	ks := newKeys(t)
	srv := newJWKSServer(t, jwkRSA("rs", &ks.rsaPriv.PublicKey), jwkEC("es", &ks.ecPriv.PublicKey), jwkEd("ed", ks.edPriv.Public().(ed25519.PublicKey)),
		map[string]any{"kty": "RSA", "use": "enc", "kid": "enc"}, map[string]any{"kty": "oct", "kid": "sym"})
	cur := now0
	j, err := NewJWKS(srv.srv.URL, JWKSClock(func() time.Time { return cur }), JWKSTTL(time.Hour), JWKSMinRefresh(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	v := &Verifier{Keys: j, Now: func() time.Time { return cur }}
	ctx := context.Background()
	for _, key := range []Key{ks.rs, ks.es, ks.ed} {
		tok, _ := Sign(goodClaims(), key)
		if _, err := v.Verify(ctx, tok); err != nil {
			t.Fatalf("%s: %v", key.Algorithm(), err)
		}
	}
	if srv.hits.Load() != 1 {
		t.Fatalf("fetched %d times, want 1 (cached)", srv.hits.Load())
	}

	rot, _ := rsa.GenerateKey(rand.Reader, 2048)
	newKey, _ := RSAKey("rs-2", rot)
	tok, _ := Sign(goodClaims(), newKey)
	if _, err := v.Verify(ctx, tok); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("rotated key before the issuer publishes it: %v", err)
	}
	if srv.hits.Load() != 1 {
		t.Fatalf("a refetch inside MinRefresh: %d", srv.hits.Load())
	}
	srv.keys.Store([]map[string]any{jwkRSA("rs", &ks.rsaPriv.PublicKey), jwkRSA("rs-2", &rot.PublicKey)})
	cur = cur.Add(2 * time.Minute)
	if _, err := v.Verify(ctx, tok); err != nil {
		t.Fatalf("rotated key after publication: %v", err)
	}
	if srv.hits.Load() != 2 {
		t.Fatalf("hits %d", srv.hits.Load())
	}
	junkKey, _ := RSAKey("nope", rot)
	junk, _ := Sign(goodClaims(), junkKey)
	for i := 0; i < 5; i++ {
		_, _ = v.Verify(ctx, junk)
	}
	if srv.hits.Load() != 2 {
		t.Fatalf("unknown kids inside MinRefresh must not refetch, hits=%d", srv.hits.Load())
	}
	cur = cur.Add(2 * time.Minute)
	for i := 0; i < 5; i++ {
		_, _ = v.Verify(ctx, junk)
	}
	if srv.hits.Load() != 3 {
		t.Fatalf("unknown kids must cost one refetch per MinRefresh, hits=%d", srv.hits.Load())
	}
}

func TestJWKSServesStaleOnFailureAndFailsColdStart(t *testing.T) {
	ks := newKeys(t)
	srv := newJWKSServer(t, jwkRSA("rs", &ks.rsaPriv.PublicKey))
	cur := now0
	j, _ := NewJWKS(srv.srv.URL, JWKSClock(func() time.Time { return cur }), JWKSTTL(time.Hour))
	v := &Verifier{Keys: j, Now: func() time.Time { return cur }}
	tok, _ := Sign(goodClaims(), ks.rs)
	if _, err := v.Verify(context.Background(), tok); err != nil {
		t.Fatal(err)
	}
	srv.fail.Store(true)
	cur = cur.Add(3 * time.Hour)
	tok, _ = Sign(Claims{Subject: "u", Expiry: cur.Add(time.Hour)}, ks.rs)
	if _, err := v.Verify(context.Background(), tok); err != nil {
		t.Fatalf("stale keys should keep serving when the issuer is down: %v", err)
	}
	cold, _ := NewJWKS(srv.srv.URL)
	if _, err := cold.Key(context.Background(), "rs", RS256); err == nil || errors.Is(err, ErrUnknownKey) {
		t.Fatalf("cold start with a failing issuer: %v", err)
	}
}

func TestNewJWKSValidatesURL(t *testing.T) {
	for _, u := range []string{"", "/relative", "http://example.com/jwks", "ftp://x/y"} {
		if _, err := NewJWKS(u); err == nil {
			t.Errorf("%q accepted", u)
		}
	}
	for _, u := range []string{"https://example.com/jwks", "http://localhost:8080/jwks", "http://127.0.0.1/jwks"} {
		if _, err := NewJWKS(u); err != nil {
			t.Errorf("%q: %v", u, err)
		}
	}
}

func TestParseJWKRejectsBadKeys(t *testing.T) {
	ks := newKeys(t)
	good, _ := json.Marshal(jwkEC("e", &ks.ecPriv.PublicKey))
	if _, err := ParseJWK(good); err != nil {
		t.Fatal(err)
	}
	offCurve, _ := json.Marshal(map[string]any{"kty": "EC", "crv": "P-256", "x": base64.RawURLEncoding.EncodeToString(make([]byte, 32)), "y": base64.RawURLEncoding.EncodeToString(append(make([]byte, 31), 1))})
	for _, bad := range []string{`{"kty":"RSA","n":"AQAB","e":"AQAB"}`, `{"kty":"EC","crv":"P-384"}`, string(offCurve), `{"kty":"RSA","alg":"RS512"}`, `nonsense`} {
		if _, err := ParseJWK([]byte(bad)); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	_ = sha256.Size
}

func TestIssuerPairAndRotation(t *testing.T) {
	ks := newKeys(t)
	cur := now0
	iss := &Issuer{Key: ks.es, Issuer: "https://iss", Audience: []string{"api"}, AccessTTL: 10 * time.Minute, RefreshTTL: 24 * time.Hour,
		Store: NewMemoryRefreshStore(), Now: func() time.Time { return cur }}
	ctx := context.Background()
	p, err := iss.Issue("u1", map[string]any{"role": "admin", "sub": "ignored", "token_use": "ignored"})
	if err != nil {
		t.Fatal(err)
	}
	if !p.AccessExpires.Equal(now0.Add(10*time.Minute)) || !p.RefreshExpires.Equal(now0.Add(24*time.Hour)) {
		t.Fatalf("%+v", p)
	}
	c, err := iss.Verifier().Verify(ctx, p.AccessToken)
	if err != nil || c.Subject != "u1" || c.String("role") != "admin" || c.String("token_use") != UseAccess {
		t.Fatalf("%+v %v", c, err)
	}
	if _, err := iss.Verifier().Verify(ctx, p.RefreshToken); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("a refresh token must not pass as an access token: %v", err)
	}
	if _, err := iss.Refresh(ctx, p.AccessToken); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("an access token must not refresh: %v", err)
	}
	cur = cur.Add(time.Hour)
	p2, err := iss.Refresh(ctx, p.RefreshToken)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := iss.Verifier().Verify(ctx, p2.AccessToken)
	if err != nil || c2.Subject != "u1" || c2.String("role") != "admin" {
		t.Fatalf("%+v %v", c2, err)
	}
	if _, err := iss.Refresh(ctx, p.RefreshToken); !errors.Is(err, ErrRefreshReused) {
		t.Fatalf("reuse: %v", err)
	}
	if _, err := iss.Refresh(ctx, p2.RefreshToken); err != nil {
		t.Fatalf("the rotated token works once: %v", err)
	}
	cur = cur.Add(48 * time.Hour)
	if _, err := iss.Refresh(ctx, p2.RefreshToken); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired refresh: %v", err)
	}
	if _, err := iss.Issue("", nil); err == nil {
		t.Fatal("empty subject accepted")
	}
}

func TestMiddleware(t *testing.T) {
	ks := newKeys(t)
	v := &Verifier{Keys: Keys{ks.hs}, Now: clock}
	var gotSub string
	var sawClaims bool
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotSub, sawClaims = Subject(r.Context())
		w.WriteHeader(204)
	})
	call := func(mw func(http.Handler) http.Handler, auth string) *httptest.ResponseRecorder {
		gotSub, sawClaims = "", false
		req := httptest.NewRequest("GET", "/", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		mw(next).ServeHTTP(rec, req)
		return rec
	}
	good, _ := Sign(goodClaims(), ks.hs)
	mw := Middleware(v)
	if rec := call(mw, "Bearer "+good); rec.Code != 204 || gotSub != "u1" || !sawClaims {
		t.Fatalf("%d %q", rec.Code, gotSub)
	}
	if rec := call(mw, "bearer "+good); rec.Code != 204 {
		t.Fatalf("scheme is case-insensitive: %d", rec.Code)
	}
	if rec := call(mw, ""); rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
	rec := call(mw, "Bearer garbage")
	if rec.Code != 401 || rec.Header().Get("WWW-Authenticate") != `Bearer error="invalid_token"` || strings.Contains(rec.Body.String(), "signature") {
		t.Fatalf("%d %v %q", rec.Code, rec.Header(), rec.Body)
	}
	if rec := call(mw, "Basic abc"); rec.Code != 401 {
		t.Fatalf("%d", rec.Code)
	}
	opt := Middleware(v, Optional())
	if rec := call(opt, ""); rec.Code != 204 || sawClaims {
		t.Fatalf("optional without token: %d", rec.Code)
	}
	if rec := call(opt, "Bearer garbage"); rec.Code != 401 {
		t.Fatalf("optional must still reject a bad token: %d", rec.Code)
	}
	custom := Middleware(v, OnError(func(w http.ResponseWriter, r *http.Request, err error) {
		if !errors.Is(err, ErrMissingToken) {
			t.Errorf("err = %v", err)
		}
		w.WriteHeader(418)
	}))
	if rec := call(custom, ""); rec.Code != 418 {
		t.Fatalf("%d", rec.Code)
	}
}
