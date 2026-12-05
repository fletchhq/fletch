package oauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

func pkcs8PEM(t *testing.T, key any) []byte {
	t.Helper()

	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func p256Key(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return k, pkcs8PEM(t, k)
}

func decodeJWT(t *testing.T, tok string) (hdr, claims map[string]any, signed string, sig []byte) {
	t.Helper()

	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	for i, dst := range []*map[string]any{&hdr, &claims} {
		b, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(b, dst) != nil {
			t.Fatalf("bad jwt part %d", i)
		}
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatal(err)
	}
	return hdr, claims, parts[0] + "." + parts[1], sig
}

func TestAppleClientSecretIsValidES256JWT(t *testing.T) {
	key, pemBytes := p256Key(t)
	now := time.Unix(1_800_000_000, 0)
	tok, err := AppleClientSecret(AppleSecret{TeamID: "TEAM123456", ClientID: "com.example.web", KeyID: "KEY1234567", PrivateKeyPEM: pemBytes, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	hdr, claims, signed, sig := decodeJWT(t, tok)
	if hdr["alg"] != "ES256" || hdr["kid"] != "KEY1234567" {
		t.Fatalf("header: %v", hdr)
	}
	if claims["iss"] != "TEAM123456" || claims["sub"] != "com.example.web" || claims["aud"] != "https://appleid.apple.com" {
		t.Fatalf("claims: %v", claims)
	}
	if exp := int64(claims["exp"].(float64)); exp != now.Add(time.Hour).Unix() {
		t.Fatalf("exp %d", exp)
	}
	if iat := int64(claims["iat"].(float64)); iat > now.Unix() {
		t.Fatalf("iat %d is in the future", iat)
	}
	if len(sig) != 64 {
		t.Fatalf("signature is %d bytes, want 64 (r||s)", len(sig))
	}
	digest := sha256.Sum256([]byte(signed))
	if !ecdsa.Verify(&key.PublicKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Fatal("signature does not verify")
	}
}

func TestAppleSecretTTLIsCapped(t *testing.T) {
	_, pemBytes := p256Key(t)
	now := time.Unix(1_800_000_000, 0)
	tok, err := AppleClientSecret(AppleSecret{TeamID: "T", ClientID: "c", KeyID: "k", PrivateKeyPEM: pemBytes, TTL: 1000 * 24 * time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	_, claims, _, _ := decodeJWT(t, tok)
	lifetime := time.Duration(int64(claims["exp"].(float64))-int64(claims["iat"].(float64))) * time.Second
	if lifetime > AppleMaxSecretTTL {
		t.Fatalf("lifetime %v exceeds Apple's maximum", lifetime)
	}
}

func TestAppleSecretSourceCachesAndRenews(t *testing.T) {
	_, pemBytes := p256Key(t)
	now := time.Unix(1_800_000_000, 0)
	src, err := NewAppleSecretSource(AppleSecret{TeamID: "T", ClientID: "c", KeyID: "k", PrivateKeyPEM: pemBytes, TTL: time.Hour, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, _ := src.Secret(ctx)
	now = now.Add(30 * time.Minute)
	if again, _ := src.Secret(ctx); again != first {
		t.Fatal("secret regenerated before its renewal margin")
	}
	now = now.Add(25 * time.Minute)
	renewed, _ := src.Secret(ctx)
	if renewed == first {
		t.Fatal("secret not renewed inside the margin")
	}
	_, claims, _, _ := decodeJWT(t, renewed)
	if int64(claims["exp"].(float64)) <= now.Add(30*time.Minute).Unix() {
		t.Fatal("renewed secret is about to expire")
	}
}

func TestAppleSecretRejectsBadKeys(t *testing.T) {
	p384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	p256, _ := p256Key(t)
	sec1, _ := x509.MarshalECPrivateKey(p256)
	cases := map[string][]byte{
		"empty":      nil,
		"garbage":    []byte("-----BEGIN PRIVATE KEY-----\nbm9wZQ==\n-----END PRIVATE KEY-----\n"),
		"not pem":    []byte("just text"),
		"p384":       pkcs8PEM(t, p384),
		"rsa":        pkcs8PEM(t, rsaKey),
		"sec1 ec":    pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: sec1}),
		"publiconly": pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: []byte{1, 2, 3}}),
	}
	for name, k := range cases {
		_, err := NewAppleSecretSource(AppleSecret{TeamID: "T", ClientID: "c", KeyID: "k", PrivateKeyPEM: k})
		if !errors.Is(err, ErrAppleKey) {
			t.Errorf("%s: err = %v, want ErrAppleKey", name, err)
		}
	}
	_, pemBytes := p256Key(t)
	for _, a := range []AppleSecret{{ClientID: "c", KeyID: "k"}, {TeamID: "t", KeyID: "k"}, {TeamID: "t", ClientID: "c"}} {
		a.PrivateKeyPEM = pemBytes
		if _, err := NewAppleSecretSource(a); err == nil {
			t.Errorf("%+v accepted", a)
		}
	}
}

func idToken(claims map[string]any) string {
	h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": "x"})
	c, _ := json.Marshal(claims)
	return b64(h) + "." + b64(c) + "." + b64([]byte("sig"))
}

func goodClaims(now time.Time) map[string]any {
	return map[string]any{"iss": "https://appleid.apple.com", "aud": "com.example.web", "exp": now.Add(time.Hour).Unix(), "iat": now.Unix(), "sub": "001234.abcd", "email": "ada@privaterelay.appleid.com", "email_verified": "true", "nonce": "n-1"}
}

func TestAppleIDTokenClaims(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	chk := IDTokenCheck{ClientID: "com.example.web", Nonce: "n-1", Now: now}
	p, err := appleIDTokenProfile(idToken(goodClaims(now)), chk)
	if err != nil {
		t.Fatal(err)
	}
	if p.Subject != "001234.abcd" || p.Email != "ada@privaterelay.appleid.com" || !p.EmailVerified {
		t.Fatalf("profile: %+v", p)
	}

	mut := func(f func(m map[string]any)) string {
		m := goodClaims(now)
		f(m)
		return idToken(m)
	}
	bad := map[string]string{
		"expired":       mut(func(m map[string]any) { m["exp"] = now.Add(-time.Second).Unix() }),
		"no exp":        mut(func(m map[string]any) { delete(m, "exp") }),
		"wrong issuer":  mut(func(m map[string]any) { m["iss"] = "https://evil.example" }),
		"wrong aud":     mut(func(m map[string]any) { m["aud"] = "other" }),
		"nonce":         mut(func(m map[string]any) { m["nonce"] = "other" }),
		"missing nonce": mut(func(m map[string]any) { delete(m, "nonce") }),
		"future iat":    mut(func(m map[string]any) { m["iat"] = now.Add(time.Hour).Unix() }),
		"no sub":        mut(func(m map[string]any) { delete(m, "sub") }),
		"not a jwt":     "abc",
		"empty":         "",
		"bad payload":   "e30.!!!.sig",
		"alg none":      b64([]byte(`{"alg":"none"}`)) + "." + b64([]byte(`{}`)) + ".",
		"bad header":    "!!!." + b64([]byte(`{}`)) + ".sig",
	}
	for name, tok := range bad {
		if _, err := appleIDTokenProfile(tok, chk); !errors.Is(err, ErrIDToken) {
			t.Errorf("%s: err = %v, want ErrIDToken", name, err)
		}
	}

	m := goodClaims(now)
	m["aud"] = []string{"x", "com.example.web"}
	m["email_verified"] = false
	p, err = appleIDTokenProfile(idToken(m), chk)
	if err != nil || p.EmailVerified {
		t.Fatalf("array aud / unverified email: %+v %v", p, err)
	}
	if _, err := appleIDTokenProfile(mut(func(m map[string]any) { delete(m, "nonce") }), IDTokenCheck{ClientID: "com.example.web", Now: now}); err != nil {
		t.Fatalf("no nonce requested: %v", err)
	}
}

func TestMergeAppleUser(t *testing.T) {
	user := `{"name":{"firstName":"Ada","lastName":"Lovelace"},"email":"ada@example.com"}`
	p, err := MergeAppleUser(Profile{Subject: "s"}, user)
	if err != nil || p.Name != "Ada Lovelace" || p.Email != "ada@example.com" || p.EmailVerified {
		t.Fatalf("merge: %+v %v", p, err)
	}
	p, _ = MergeAppleUser(Profile{Subject: "s", Name: "Token Name", Email: "tok@example.com", EmailVerified: true}, user)
	if p.Name != "Token Name" || p.Email != "tok@example.com" || !p.EmailVerified {
		t.Fatalf("form field overrode id_token claims: %+v", p)
	}
	if p, err := MergeAppleUser(Profile{Subject: "s"}, ""); err != nil || p.Name != "" {
		t.Fatalf("empty: %+v %v", p, err)
	}
	if _, err := MergeAppleUser(Profile{}, "{not json"); err == nil {
		t.Fatal("malformed accepted")
	}
	if _, err := MergeAppleUser(Profile{}, `{"name":{"firstName":"`+strings.Repeat("A", appleUserMax)+`"}}`); err == nil {
		t.Fatal("oversized accepted")
	}
	p, _ = MergeAppleUser(Profile{}, `{"name":{"firstName":"Ev\u0007il","lastName":"\n"},"email":"not an email"}`)
	if p.Name != "Evil" || p.Email != "" {
		t.Fatalf("sanitize: %+v", p)
	}
}

type appleHarness struct {
	t       *testing.T
	srv     *httptest.Server
	app     *httptest.Server
	login   *Login
	reg     *Registry
	key     *ecdsa.PrivateKey
	idToken func(nonce string) string
	secrets []string
	nonce   string
}

func newAppleHarness(t *testing.T, viaRegistry bool, ropts ...RegistryOption) (*appleHarness, *browser) {
	t.Helper()

	h := &appleHarness{t: t}
	key, pemBytes := p256Key(t)
	h.key = key
	mux := http.NewServeMux()
	mux.HandleFunc("/authorize", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		h.secrets = append(h.secrets, r.PostForm.Get("client_secret"))
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "id_token": h.idToken(h.nonce), "expires_in": 3600})
	})
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)

	appMux := http.NewServeMux()
	h.app = httptest.NewServer(appMux)
	t.Cleanup(h.app.Close)

	cfg, err := AppleConfig(AppleSecret{TeamID: "TEAM", ClientID: "com.example.web", KeyID: "KID", PrivateKeyPEM: pemBytes}, h.app.URL+"/auth/apple/callback")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Endpoint.AuthURL = h.srv.URL + "/authorize"
	cfg.Endpoint.TokenURL = h.srv.URL + "/token"
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	store := auth.MemorySessions()
	secret := []byte(strings.Repeat("k", 32))
	if viaRegistry {
		reg, err := NewRegistry(store, secret, append([]RegistryOption{WithLoginOptions(Secure(false))}, ropts...)...)
		if err != nil {
			t.Fatal(err)
		}
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
		reg.Mount(appMux)
		h.reg = reg
	} else {
		l, err := NewLogin(c, store, secret, Secure(false))
		if err != nil {
			t.Fatal(err)
		}
		appMux.Handle("/auth/apple", l.LoginHandler())
		appMux.Handle("/auth/apple/callback", l.CallbackHandler())
		h.login = l
	}
	return h, newBrowser(t, h.app)
}

// begin starts the flow and returns the state and nonce Apple would echo.
func (h *appleHarness) begin(b *browser) (state, nonce string, q url.Values) {
	h.t.Helper()

	resp, err := b.client.Get(h.app.URL + "/auth/apple")
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	q = loc.Query()
	if q.Get("response_mode") != "form_post" || q.Get("nonce") == "" || q.Get("code_challenge_method") != "S256" || q.Get("scope") != "name email" {
		h.t.Fatalf("authorize query: %v", q)
	}
	h.nonce = q.Get("nonce")
	return q.Get("state"), q.Get("nonce"), q
}

func (h *appleHarness) post(b *browser, form url.Values) *http.Response {
	h.t.Helper()

	resp, err := b.client.PostForm(h.app.URL+"/auth/apple/callback", form)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func appleServerToken(h *appleHarness) {
	h.idToken = func(nonce string) string {
		c := goodClaims(time.Now())
		c["nonce"] = nonce
		return idToken(c)
	}
}

func TestAppleFormPostFlow(t *testing.T) {
	for _, viaRegistry := range []bool{false, true} {
		name := "login"
		if viaRegistry {
			name = "registry"
		}
		t.Run(name, func(t *testing.T) {
			h, b := newAppleHarness(t, viaRegistry)
			appleServerToken(h)
			state, _, _ := h.begin(b)

			// A GET callback with the code in the URL is refused for form_post.
			resp, _ := b.client.Get(h.app.URL + "/auth/apple/callback?code=c&state=" + state)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("GET callback: %d", resp.StatusCode)
			}
			state, _, _ = h.begin(b)

			user := `{"name":{"firstName":"Ada","lastName":"Lovelace"},"email":"ada@example.com"}`
			r := h.post(b, url.Values{"code": {"c"}, "state": {state}, "user": {user}})
			if r.StatusCode != http.StatusSeeOther {
				t.Fatalf("callback: %d", r.StatusCode)
			}
			if len(h.secrets) != 1 || len(strings.Split(h.secrets[0], ".")) != 3 {
				t.Fatalf("token request did not carry a JWT client secret: %q", h.secrets)
			}
			_, claims, _, _ := decodeJWT(t, h.secrets[0])
			if claims["sub"] != "com.example.web" {
				t.Fatalf("secret claims: %v", claims)
			}
			if len(r.Cookies()) == 0 {
				t.Fatal("no session cookie")
			}
		})
	}
}

func TestAppleCallbackRejections(t *testing.T) {
	for _, viaRegistry := range []bool{false, true} {
		h, b := newAppleHarness(t, viaRegistry)
		appleServerToken(h)

		state, _, _ := h.begin(b)
		if r := h.post(b, url.Values{"code": {"c"}, "state": {"wrong"}}); r.StatusCode != http.StatusBadRequest {
			t.Errorf("registry=%v wrong state: %d", viaRegistry, r.StatusCode)
		}
		if r := h.post(b, url.Values{"code": {"c"}, "state": {state}}); r.StatusCode != http.StatusBadRequest {
			t.Errorf("registry=%v flow cookie was reusable after a failure: %d", viaRegistry, r.StatusCode)
		}

		state, _, _ = h.begin(b)
		if r := h.post(b, url.Values{"code": {"c"}}); r.StatusCode != http.StatusBadRequest {
			t.Errorf("registry=%v missing state: %d", viaRegistry, r.StatusCode)
		}

		fresh := newBrowser(t, h.app)
		if r := h.post(fresh, url.Values{"code": {"c"}, "state": {state}}); r.StatusCode != http.StatusBadRequest {
			t.Errorf("registry=%v no flow cookie (CSRF): %d", viaRegistry, r.StatusCode)
		}

		state, _, _ = h.begin(b)
		h.idToken = func(string) string {
			c := goodClaims(time.Now())
			c["exp"] = time.Now().Add(-time.Hour).Unix()
			return idToken(c)
		}
		if r := h.post(b, url.Values{"code": {"c"}, "state": {state}}); r.StatusCode != http.StatusBadRequest {
			t.Errorf("registry=%v expired id_token: %d", viaRegistry, r.StatusCode)
		}

		state, _, _ = h.begin(b)
		h.idToken = func(string) string { return "malformed" }
		if r := h.post(b, url.Values{"code": {"c"}, "state": {state}}); r.StatusCode != http.StatusBadRequest {
			t.Errorf("registry=%v malformed id_token: %d", viaRegistry, r.StatusCode)
		}

		state, _, _ = h.begin(b)
		h.idToken = func(string) string { return idToken(goodClaims(time.Now())) }
		if r := h.post(b, url.Values{"code": {"c"}, "state": {state}}); r.StatusCode != http.StatusBadRequest {
			t.Errorf("registry=%v replayed id_token with wrong nonce: %d", viaRegistry, r.StatusCode)
		}
	}
}

func TestAppleFlowCookieIsSameSiteNone(t *testing.T) {
	c, err := New(Config{Preset: Apple(), ClientID: "c", ClientSecret: "s", RedirectURL: "https://app.example/cb"})
	if err != nil {
		t.Fatal(err)
	}
	l, err := NewLogin(c, auth.MemorySessions(), []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	l.LoginHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	ck := rec.Result().Cookies()
	if len(ck) != 1 || ck[0].SameSite != http.SameSiteNoneMode || !ck[0].Secure {
		t.Fatalf("flow cookie: %+v", ck)
	}
	g := Google()
	g2, _ := New(Config{Preset: g, ClientID: "c", RedirectURL: "https://app.example/cb"})
	l2, _ := NewLogin(g2, auth.MemorySessions(), []byte(strings.Repeat("k", 32)))
	rec = httptest.NewRecorder()
	l2.LoginHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
	if ck := rec.Result().Cookies(); len(ck) != 1 || ck[0].SameSite != http.SameSiteLaxMode {
		t.Fatalf("non-form_post flow cookie: %+v", ck)
	}
}

func TestAppleCrossSiteLinkCompletesOnSameSiteGET(t *testing.T) {
	var mu sync.Mutex
	var links []string
	var linked Profile
	uidOf := func(r *http.Request) (string, error) {
		ck, err := r.Cookie("uid")
		if err != nil {
			return "", auth.ErrUnauthenticated
		}
		return ck.Value, nil
	}
	h, b := newAppleHarness(t, true, CurrentUser(uidOf), OnLink(func(_ context.Context, user string, p Profile) error {
		mu.Lock()
		defer mu.Unlock()
		links = append(links, user)
		linked = p
		return nil
	}))
	appleServerToken(h)
	uid := func(v string) *http.Cookie { return &http.Cookie{Name: "uid", Value: v} }

	// A cross-site POST never carries the SameSite=Lax session cookie ("uid"
	// here), so it is deliberately not attached to the callback POST.
	run := func(t *testing.T) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, h.app.URL+"/auth/apple/link", nil)
		req.Header.Set("Origin", h.app.URL)
		req.AddCookie(uid("alice"))
		resp, err := b.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("link start: %d", resp.StatusCode)
		}
		loc, _ := url.Parse(resp.Header.Get("Location"))
		h.nonce = loc.Query().Get("nonce")
		user := `{"name":{"firstName":"Ada","lastName":"Lovelace"},"email":"ada@example.com"}`
		post := h.post(b, url.Values{"code": {"c"}, "state": {loc.Query().Get("state")}, "user": {user}})
		if post.StatusCode != http.StatusSeeOther || post.Header.Get("Location") != "/auth/apple/link/complete" {
			t.Fatalf("callback: %d %q", post.StatusCode, post.Header.Get("Location"))
		}
		mu.Lock()
		defer mu.Unlock()
		if len(links) != 0 {
			t.Fatalf("OnLink ran before same-site completion: %v", links)
		}
		return post
	}
	complete := func(path string, c *http.Cookie) int {
		req, _ := http.NewRequest(http.MethodGet, h.app.URL+path, nil)
		if c != nil {
			req.AddCookie(c)
		}
		resp, err := b.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	t.Run("happy", func(t *testing.T) {
		run(t)
		if got := complete("/auth/apple/link/complete", uid("alice")); got != http.StatusSeeOther {
			t.Fatalf("complete: %d", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(links) != 1 || links[0] != "alice" || linked.Name != "Ada Lovelace" || linked.Email == "" {
			t.Fatalf("link: %v %+v", links, linked)
		}
	})
	reset := func() { mu.Lock(); links = nil; mu.Unlock() }
	t.Run("unauthenticated", func(t *testing.T) {
		reset()
		run(t)
		if got := complete("/auth/apple/link/complete", nil); got != http.StatusUnauthorized {
			t.Fatalf("complete: %d", got)
		}
		if len(links) != 0 {
			t.Fatal("linked")
		}
	})
	t.Run("other user", func(t *testing.T) {
		reset()
		run(t)
		if got := complete("/auth/apple/link/complete", uid("mallory")); got == http.StatusSeeOther || got < 400 {
			t.Fatalf("complete: %d", got)
		}
		if len(links) != 0 {
			t.Fatal("linked for another user")
		}
	})
	t.Run("cross provider", func(t *testing.T) {
		reset()
		g := newIDP(t).client(t, func(c *Config) { c.Name = "google"; c.RedirectURL = h.app.URL + "/auth/google/callback" })
		if err := h.reg.Add(g); err != nil {
			t.Fatal(err)
		}
		run(t)
		if got := complete("/auth/google/link/complete", uid("alice")); got != http.StatusBadRequest {
			t.Fatalf("complete: %d", got)
		}
		if len(links) != 0 {
			t.Fatal("linked")
		}
	})
	t.Run("replay", func(t *testing.T) {
		reset()
		run(t)
		complete("/auth/apple/link/complete", uid("alice"))
		reset()
		if got := complete("/auth/apple/link/complete", uid("alice")); got != http.StatusBadRequest || len(links) != 0 {
			t.Fatalf("replay: %d %v", got, links)
		}
	})
}
