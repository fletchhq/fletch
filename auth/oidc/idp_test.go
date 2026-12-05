package oidc

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testClientID     = "fletch-app"
	testClientSecret = "client-secret-value-do-not-leak"
	testRedirect     = "http://127.0.0.1:9999/auth/callback"
	testAccessToken  = "access-token-xyz"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type testKey struct {
	kid   string
	alg   string
	rsa   *rsa.PrivateKey
	ec    *ecdsa.PrivateKey
	mldsa *mldsa.PrivateKey
	// published, when set, replaces the JWK the fake IdP serves for the key.
	published map[string]string
}

var (
	rsaOnce  sync.Once
	rsaPool  []*rsa.PrivateKey
	rsaPoolN = 3
)

func rsaKey(t *testing.T, i int) *rsa.PrivateKey {
	t.Helper()
	rsaOnce.Do(func() {
		for range rsaPoolN {
			k, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				panic(err)
			}
			rsaPool = append(rsaPool, k)
		}
	})
	return rsaPool[i]
}

func newRSAKey(t *testing.T, kid string, i int) testKey {
	t.Helper()

	return testKey{kid: kid, alg: "RS256", rsa: rsaKey(t, i)}
}

func newECKey(t *testing.T, kid string) testKey {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return testKey{kid: kid, alg: "ES256", ec: k}
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func (k testKey) jwk(t *testing.T) map[string]string {
	t.Helper()
	if k.published != nil {
		return k.published
	}
	if k.mldsa != nil {
		return map[string]string{"kty": "AKP", "kid": k.kid, "use": "sig", "alg": k.alg, "pub": b64(k.mldsa.PublicKey().Bytes())}
	}
	if k.rsa != nil {
		return map[string]string{
			"kty": "RSA", "kid": k.kid, "use": "sig", "alg": "RS256",
			"n": b64(k.rsa.N.Bytes()), "e": b64(big.NewInt(int64(k.rsa.E)).Bytes()),
		}
	}
	pub, err := k.ec.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{
		"kty": "EC", "kid": k.kid, "use": "sig", "alg": "ES256", "crv": "P-256",
		"x": b64(pub[1:33]), "y": b64(pub[33:]),
	}
}

func (k testKey) sign(t *testing.T, signingInput string) []byte {
	t.Helper()
	if k.mldsa != nil {
		sig, err := k.mldsa.Sign(rand.Reader, []byte(signingInput), crypto.Hash(0))
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	digest := sha256.Sum256([]byte(signingInput))
	if k.rsa != nil {
		sig, err := rsa.SignPKCS1v15(rand.Reader, k.rsa, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		return sig
	}
	r, s, err := ecdsa.Sign(rand.Reader, k.ec, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig
}

func encodeJWT(t *testing.T, k testKey, header, claims map[string]any) string {
	t.Helper()
	hb, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	in := b64(hb) + "." + b64(cb)
	return in + "." + b64(k.sign(t, in))
}

type authRequest struct {
	challenge, nonce, redirect, clientID string
	used                                 bool
}

type fakeIDP struct {
	t     *testing.T
	srv   *httptest.Server
	clock *testClock

	mu        sync.Mutex
	signer    testKey
	published []testKey
	codes     map[string]*authRequest
	issuer    string
	mutate    func(header, claims map[string]any)
	tamper    func(token string) string
	lastForm  url.Values
	lastBasic [2]string
	redirects map[string]redirectTo

	discoveryHits atomic.Int32
	jwksHits      atomic.Int32
	tokenHits     atomic.Int32
}

func newFakeIDP(t *testing.T, clock *testClock, signer testKey) *fakeIDP {
	t.Helper()
	idp := &fakeIDP{t: t, clock: clock, signer: signer, published: []testKey{signer}, codes: map[string]*authRequest{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", idp.discovery)
	mux.HandleFunc("GET /jwks", idp.jwks)
	mux.HandleFunc("GET /authorize", idp.authorize)
	mux.HandleFunc("POST /token", idp.token)
	idp.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idp.mu.Lock()
		to, ok := idp.redirects[r.URL.Path]
		idp.mu.Unlock()
		if ok {
			http.Redirect(w, r, to.url, to.status)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	idp.issuer = idp.srv.URL
	t.Cleanup(idp.srv.Close)
	return idp
}

func (idp *fakeIDP) setSigner(k testKey, published ...testKey) {
	idp.mu.Lock()
	idp.signer, idp.published = k, published
	idp.mu.Unlock()
}

type redirectTo struct {
	url    string
	status int
}

func (idp *fakeIDP) redirect(path, to string, status int) {
	idp.mu.Lock()
	if idp.redirects == nil {
		idp.redirects = map[string]redirectTo{}
	}
	idp.redirects[path] = redirectTo{to, status}
	idp.mu.Unlock()
}

func (idp *fakeIDP) discovery(w http.ResponseWriter, _ *http.Request) {
	idp.discoveryHits.Add(1)
	idp.mu.Lock()
	iss := idp.issuer
	idp.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                iss,
		"authorization_endpoint":                idp.srv.URL + "/authorize",
		"token_endpoint":                        idp.srv.URL + "/token",
		"jwks_uri":                              idp.srv.URL + "/jwks",
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
		"id_token_signing_alg_values_supported": []string{"RS256", "ES256"},
	})
}

func (idp *fakeIDP) jwks(w http.ResponseWriter, _ *http.Request) {
	idp.jwksHits.Add(1)
	idp.mu.Lock()
	keys := make([]map[string]string, 0, len(idp.published))
	for _, k := range idp.published {
		keys = append(keys, k.jwk(idp.t))
	}
	idp.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

func (idp *fakeIDP) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
		q.Get("code_challenge") == "" || q.Get("client_id") != testClientID || q.Get("redirect_uri") != testRedirect {
		http.Error(w, "bad authorize request", http.StatusBadRequest)
		return
	}
	code := b64([]byte(q.Get("state") + q.Get("nonce")))[:24]
	idp.mu.Lock()
	idp.codes[code] = &authRequest{challenge: q.Get("code_challenge"), nonce: q.Get("nonce"), redirect: q.Get("redirect_uri"), clientID: q.Get("client_id")}
	idp.mu.Unlock()
	cb, _ := url.Parse(q.Get("redirect_uri"))
	cq := url.Values{"code": {code}, "state": {q.Get("state")}}
	cb.RawQuery = cq.Encode()
	http.Redirect(w, r, cb.String(), http.StatusFound)
}

func (idp *fakeIDP) token(w http.ResponseWriter, r *http.Request) {
	idp.tokenHits.Add(1)
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	user, pass, ok := r.BasicAuth()
	idp.mu.Lock()
	defer idp.mu.Unlock()
	idp.lastForm, idp.lastBasic = r.PostForm, [2]string{user, pass}
	if !ok || user != testClientID || pass != testClientSecret {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	req := idp.codes[r.PostForm.Get("code")]
	if req == nil || req.used || r.PostForm.Get("grant_type") != "authorization_code" ||
		r.PostForm.Get("redirect_uri") != req.redirect {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	req.used = true
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if b64(sum[:]) != req.challenge {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	now := idp.clock.Now()
	at := sha256.Sum256([]byte(testAccessToken))
	claims := map[string]any{
		"iss": idp.srv.URL, "sub": "user-123", "aud": testClientID,
		"exp": now.Add(5 * time.Minute).Unix(), "iat": now.Unix(), "nonce": req.nonce,
		"email": "ada@example.com", "email_verified": true, "name": "Ada", "at_hash": b64(at[:16]),
	}
	header := map[string]any{"alg": idp.signer.alg, "kid": idp.signer.kid, "typ": "JWT"}
	if idp.mutate != nil {
		idp.mutate(header, claims)
	}
	tok := encodeJWT(idp.t, idp.signer, header, claims)
	if idp.tamper != nil {
		tok = idp.tamper(tok)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": testAccessToken, "token_type": "Bearer", "expires_in": 300, "id_token": tok,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
