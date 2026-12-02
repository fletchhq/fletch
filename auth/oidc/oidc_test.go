package oidc

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

var testSecret = []byte("0123456789abcdef0123456789abcdef-signing")

type harness struct {
	t       *testing.T
	clock   *testClock
	idp     *fakeIdP
	store   auth.SessionStore
	p       *Provider
	lastErr error
}

func newHarness(t *testing.T, signer testKey, opts ...Option) *harness {
	t.Helper()
	h := &harness{t: t, clock: &testClock{t: time.Unix(1_800_000_000, 0)}}
	h.idp = newFakeIdP(t, h.clock, signer)
	h.store = auth.MemorySessions(auth.WithClock(h.clock.Now))
	base := []Option{
		Issuer(h.idp.srv.URL), ClientID(testClientID), ClientSecret(testClientSecret),
		RedirectURL(testRedirect), Scopes("email", "profile"), Sessions(h.store), Secret(testSecret),
		HTTPClient(h.idp.srv.Client()), Clock(h.clock.Now),
		ErrorHandler(func(w http.ResponseWriter, _ *http.Request, err error) {
			h.lastErr = err
			http.Error(w, "test error", http.StatusTeapot)
		}),
	}
	p, err := New(append(base, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	h.p = p
	return h
}

func serve(hd http.Handler, method, target string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	for _, c := range cookies {
		if c != nil {
			req.AddCookie(c)
		}
	}
	rec := httptest.NewRecorder()
	hd.ServeHTTP(rec, req)
	return rec
}

func cookieNamed(rec *httptest.ResponseRecorder, name string) *http.Cookie {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

func (h *harness) login(returnTo string) (*http.Cookie, *url.URL) {
	h.t.Helper()
	target := "/auth/login"
	if returnTo != "" {
		target += "?return_to=" + url.QueryEscape(returnTo)
	}
	rec := serve(h.p.LoginHandler(), http.MethodGet, target)
	if rec.Code != http.StatusFound {
		h.t.Fatalf("login status %d: %v", rec.Code, h.lastErr)
	}
	flow := cookieNamed(rec, "fletch_oidc_flow")
	if flow == nil {
		h.t.Fatal("login set no flow cookie")
	}
	u, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		h.t.Fatal(err)
	}
	return flow, u
}

func (h *harness) authorize(authURL *url.URL) *url.URL {
	h.t.Helper()
	c := h.idp.srv.Client()
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := c.Get(authURL.String())
	if err != nil {
		h.t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusFound {
		h.t.Fatalf("authorize status %d", res.StatusCode)
	}
	cb, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		h.t.Fatal(err)
	}
	return cb
}

func (h *harness) callback(cb *url.URL, flow *http.Cookie) *httptest.ResponseRecorder {
	h.t.Helper()
	h.lastErr = nil
	return serve(h.p.CallbackHandler(), http.MethodGet, cb.RequestURI(), flow)
}

func (h *harness) fullLogin() *http.Cookie {
	h.t.Helper()
	flow, authURL := h.login("/dashboard")
	rec := h.callback(h.authorize(authURL), flow)
	if rec.Code != http.StatusSeeOther {
		h.t.Fatalf("callback status %d: %v", rec.Code, h.lastErr)
	}
	sess := cookieNamed(rec, "fletch_session")
	if sess == nil || sess.Value == "" {
		h.t.Fatal("callback set no session cookie")
	}
	return sess
}

func (h *harness) authenticate(cookies ...*http.Cookie) (string, error) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	return h.p.Authenticate(req)
}

func (h *harness) expectRejected(rec *httptest.ResponseRecorder, target error, contains string) {
	h.t.Helper()
	if rec.Code != http.StatusTeapot {
		h.t.Fatalf("status = %d, want rejection", rec.Code)
	}
	if !errors.Is(h.lastErr, target) {
		h.t.Fatalf("err = %v, want %v", h.lastErr, target)
	}
	if !strings.Contains(h.lastErr.Error(), contains) {
		h.t.Fatalf("err = %q, want it to mention %q", h.lastErr, contains)
	}
	if c := cookieNamed(rec, "fletch_session"); c != nil && c.Value != "" {
		h.t.Fatal("a session cookie was issued on a rejected callback")
	}
}

func TestHappyPathRS256(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	flow, authURL := h.login("/dashboard?tab=1")

	if !flow.HttpOnly || !flow.Secure || flow.SameSite != http.SameSiteLaxMode || flow.MaxAge != 600 {
		t.Fatalf("flow cookie attributes: %+v", flow)
	}
	q := authURL.Query()
	if got := authURL.Scheme + "://" + authURL.Host + authURL.Path; got != h.idp.srv.URL+"/authorize" {
		t.Fatalf("authorize endpoint = %s", got)
	}
	for k, want := range map[string]string{
		"response_type": "code", "client_id": testClientID, "redirect_uri": testRedirect,
		"scope": "openid email profile", "code_challenge_method": "S256",
	} {
		if q.Get(k) != want {
			t.Fatalf("%s = %q, want %q", k, q.Get(k), want)
		}
	}
	for _, k := range []string{"state", "nonce", "code_challenge"} {
		if len(q.Get(k)) != 43 {
			t.Fatalf("%s = %q, want 256-bit base64url", k, q.Get(k))
		}
	}
	if q.Get("state") == q.Get("nonce") {
		t.Fatal("state and nonce must be independent")
	}
	if strings.Contains(authURL.String(), testClientSecret) {
		t.Fatal("authorize URL leaks the client secret")
	}

	cb := h.authorize(authURL)
	rec := h.callback(cb, flow)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/dashboard?tab=1" {
		t.Fatalf("callback = %d %q (%v)", rec.Code, rec.Header().Get("Location"), h.lastErr)
	}
	if cleared := cookieNamed(rec, "fletch_oidc_flow"); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatal("callback did not clear the flow cookie")
	}

	verifier := h.idp.lastForm.Get("code_verifier")
	sum := sha256.Sum256([]byte(verifier))
	if b64(sum[:]) != q.Get("code_challenge") {
		t.Fatal("token request verifier does not match the S256 challenge")
	}
	if h.idp.lastBasic != [2]string{testClientID, testClientSecret} || h.idp.lastForm.Get("client_secret") != "" {
		t.Fatal("client did not authenticate with client_secret_basic")
	}

	sess := cookieNamed(rec, "fletch_session")
	if sess == nil || !sess.HttpOnly || sess.SameSite != http.SameSiteLaxMode {
		t.Fatalf("session cookie: %+v", sess)
	}
	sub, err := h.authenticate(sess)
	if err != nil || sub != "user-123" {
		t.Fatalf("Authenticate = %q, %v", sub, err)
	}
	if strings.Contains(sess.Value, "user-123") {
		t.Fatal("session cookie carries the subject")
	}

	out := serve(h.p.LogoutHandler(), http.MethodPost, "/auth/logout", sess)
	if out.Code != http.StatusSeeOther || out.Header().Get("Location") != "/" {
		t.Fatalf("logout = %d %q", out.Code, out.Header().Get("Location"))
	}
	if c := cookieNamed(out, "fletch_session"); c == nil || c.MaxAge >= 0 {
		t.Fatal("logout did not clear the session cookie")
	}
	if _, err := h.authenticate(sess); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("old cookie after logout: %v", err)
	}
	if h.idp.discoveryHits.Load() != 1 || h.idp.jwksHits.Load() != 1 {
		t.Fatalf("discovery=%d jwks=%d, want 1 each (cached)", h.idp.discoveryHits.Load(), h.idp.jwksHits.Load())
	}
}

func TestHappyPathES256AndSessionData(t *testing.T) {
	var got Claims
	h := newHarness(t, newECKey(t, "ec-1"), UserMapper(func(_ context.Context, c Claims) (User, error) {
		got = c
		return User{Subject: "app:" + c.Subject, Data: map[string]string{"email": c.Email}}, nil
	}))
	sess := h.fullLogin()
	sub, err := h.authenticate(sess)
	if err != nil || sub != "app:user-123" {
		t.Fatalf("Authenticate = %q, %v", sub, err)
	}
	if got.Email != "ada@example.com" || !got.EmailVerified || got.Name != "Ada" || got.Issuer != h.idp.srv.URL {
		t.Fatalf("claims: %+v", got)
	}
	if _, ok := got.Raw["at_hash"]; !ok {
		t.Fatal("Raw claims missing")
	}
}

func TestConstructorDoesNoIO(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return nil, errors.New("no network")
	})}
	p, err := New(Issuer("https://issuer.example"), ClientID("c"), RedirectURL("https://app.example/cb"),
		Sessions(auth.MemorySessions()), Secret(testSecret), HTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	_ = p.Describe()
	if _, err := p.Authenticate(httptest.NewRequest(http.MethodGet, "/", nil)); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("Authenticate without cookie: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("%d network calls before first login", calls.Load())
	}
	rec := serve(p.LoginHandler(), http.MethodGet, "/login")
	if calls.Load() != 1 || rec.Code != http.StatusBadGateway {
		t.Fatalf("first login: calls=%d status=%d", calls.Load(), rec.Code)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNewValidates(t *testing.T) {
	good := func() []Option {
		return []Option{Issuer("https://i.example"), ClientID("c"), RedirectURL("https://a.example/cb"),
			Sessions(auth.MemorySessions()), Secret(testSecret)}
	}
	cases := map[string]Option{
		"missing issuer":      Issuer(""),
		"http issuer":         Issuer("http://i.example"),
		"relative redirect":   RedirectURL("/cb"),
		"missing client":      ClientID(""),
		"short secret":        Secret([]byte("short")),
		"nil store":           Sessions(nil),
		"absolute postlogout": PostLogoutURL("https://evil.example/"),
	}
	for name, bad := range cases {
		if _, err := New(append(good(), bad)...); err == nil {
			t.Errorf("%s: New succeeded", name)
		}
	}
	if _, err := New(append(good(), Issuer("http://127.0.0.1:8080"))...); err != nil {
		t.Errorf("loopback http issuer rejected: %v", err)
	}
}

func TestDescribeRedactsSecrets(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	d := h.p.Describe()
	b, _ := json.Marshal(d)
	for _, leak := range []string{testClientSecret, string(testSecret)} {
		if strings.Contains(string(b), leak) {
			t.Fatalf("Describe leaks a secret: %s", b)
		}
	}
	if d.Provider != "auth.oidc" || d.Settings["client_secret"] != auth.Redacted ||
		d.Settings["signing_key"] != auth.Redacted || d.Settings["session_secret"] != auth.Redacted ||
		d.Settings["issuer"] != h.idp.srv.URL || d.Settings["pkce"] != "S256" {
		t.Fatalf("Describe settings: %v", d.Settings)
	}
}

func TestCallbackRejectsBadFlow(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))

	t.Run("state mismatch", func(t *testing.T) {
		flow, authURL := h.login("")
		cb := h.authorize(authURL)
		q := cb.Query()
		q.Set("state", "attacker-state")
		cb.RawQuery = q.Encode()
		h.expectRejected(h.callback(cb, flow), ErrFlow, "state mismatch")
		if h.idp.tokenHits.Load() != 0 {
			t.Fatal("code was exchanged despite a state mismatch")
		}
	})
	t.Run("missing flow cookie", func(t *testing.T) {
		_, authURL := h.login("")
		h.expectRejected(h.callback(h.authorize(authURL), nil), ErrFlow, "missing flow cookie")
	})
	t.Run("forged flow cookie", func(t *testing.T) {
		flow, authURL := h.login("")
		cb := h.authorize(authURL)
		payload, _, _ := strings.Cut(flow.Value, ".")
		b, _ := decodeSegment(payload)
		var f flowState
		_ = json.Unmarshal(b, &f)
		f.ReturnTo = "/admin"
		nb, _ := json.Marshal(f)
		m := hmac.New(sha256.New, []byte("wrong-key-wrong-key-wrong-key-xx"))
		m.Write([]byte(b64(nb)))
		forged := &http.Cookie{Name: flow.Name, Value: b64(nb) + "." + b64(m.Sum(nil))}
		h.expectRejected(h.callback(cb, forged), ErrFlow, "signature")
	})
	t.Run("expired flow", func(t *testing.T) {
		flow, authURL := h.login("")
		cb := h.authorize(authURL)
		h.clock.Advance(11 * time.Minute)
		h.expectRejected(h.callback(cb, flow), ErrFlow, "expired")
	})
	t.Run("issuer error", func(t *testing.T) {
		flow, authURL := h.login("")
		cb, _ := url.Parse(testRedirect + "?error=access_denied&state=" + authURL.Query().Get("state"))
		h.expectRejected(h.callback(cb, flow), ErrToken, "access_denied")
	})
	t.Run("code replay", func(t *testing.T) {
		flow, authURL := h.login("")
		cb := h.authorize(authURL)
		if rec := h.callback(cb, flow); rec.Code != http.StatusSeeOther {
			t.Fatalf("first callback: %d %v", rec.Code, h.lastErr)
		}
		h.expectRejected(h.callback(cb, flow), ErrToken, "invalid_grant")
	})
	t.Run("pkce verifier mismatch", func(t *testing.T) {
		_, authA := h.login("")
		flowB, authB := h.login("")
		cbA := h.authorize(authA)
		q := cbA.Query()
		q.Set("state", authB.Query().Get("state"))
		cbA.RawQuery = q.Encode()
		h.expectRejected(h.callback(cbA, flowB), ErrToken, "invalid_grant")
	})
}

func TestCallbackRejectsBadIDToken(t *testing.T) {
	rsa1 := newRSAKey(t, "rsa-1", 0)
	cases := []struct {
		name     string
		mutate   func(h, c map[string]any)
		tamper   func(string) string
		contains string
	}{
		{name: "missing nonce", mutate: func(_, c map[string]any) { delete(c, "nonce") }, contains: "nonce"},
		{name: "wrong nonce", mutate: func(_, c map[string]any) { c["nonce"] = "replayed-nonce" }, contains: "nonce"},
		{name: "wrong issuer", mutate: func(_, c map[string]any) { c["iss"] = "https://evil.example" }, contains: "issuer"},
		{name: "wrong audience", mutate: func(_, c map[string]any) { c["aud"] = "other-app" }, contains: "audience"},
		{name: "multi aud without azp", mutate: func(_, c map[string]any) { c["aud"] = []string{testClientID, "other"} }, contains: "azp"},
		{name: "wrong azp", mutate: func(_, c map[string]any) { c["azp"] = "other" }, contains: "azp"},
		{name: "expired", mutate: func(_, c map[string]any) { c["exp"] = c["iat"].(int64) - 120 }, contains: "expired"},
		{name: "missing exp", mutate: func(_, c map[string]any) { delete(c, "exp") }, contains: "exp"},
		{name: "not yet valid", mutate: func(_, c map[string]any) { c["nbf"] = c["iat"].(int64) + 600 }, contains: "not yet valid"},
		{name: "issued in future", mutate: func(_, c map[string]any) { c["iat"] = c["iat"].(int64) + 600 }, contains: "iat"},
		{name: "missing sub", mutate: func(_, c map[string]any) { delete(c, "sub") }, contains: "sub"},
		{name: "at_hash mismatch", mutate: func(_, c map[string]any) { c["at_hash"] = "AAAAAAAAAAAAAAAAAAAAAA" }, contains: "at_hash"},
		{name: "crit header", mutate: func(h, _ map[string]any) { h["crit"] = []string{"exp"} }, contains: "crit"},
		{name: "unknown kid", mutate: func(h, _ map[string]any) { h["kid"] = "nope" }, contains: "unknown key"},
		{name: "kid of wrong key type", mutate: func(h, _ map[string]any) { h["alg"] = "ES256" }, contains: "unknown key"},
		{name: "tampered signature", tamper: func(tok string) string {
			i := strings.LastIndexByte(tok, '.')
			sig, _ := decodeSegment(tok[i+1:])
			sig[0] ^= 0xff
			return tok[:i+1] + b64(sig)
		}, contains: "bad signature"},
		{name: "tampered payload", tamper: func(tok string) string {
			parts := strings.Split(tok, ".")
			pb, _ := decodeSegment(parts[1])
			pb = []byte(strings.Replace(string(pb), "user-123", "admin-01", 1))
			return parts[0] + "." + b64(pb) + "." + parts[2]
		}, contains: "bad signature"},
		{name: "alg none", tamper: func(tok string) string {
			parts := strings.Split(tok, ".")
			return b64([]byte(`{"alg":"none","kid":"rsa-1"}`)) + "." + parts[1] + "."
		}, contains: `alg "none"`},
		{name: "HS256 key confusion", tamper: func(tok string) string {
			parts := strings.Split(tok, ".")
			hdr := b64([]byte(`{"alg":"HS256","kid":"rsa-1"}`))
			m := hmac.New(sha256.New, rsa1.rsa.N.Bytes())
			m.Write([]byte(hdr + "." + parts[1]))
			return hdr + "." + parts[1] + "." + b64(m.Sum(nil))
		}, contains: `alg "HS256"`},
		{name: "padded base64", tamper: func(tok string) string { return tok + "=" }, contains: "encoding"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, rsa1)
			h.idp.mutate, h.idp.tamper = tc.mutate, tc.tamper
			flow, authURL := h.login("")
			h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, tc.contains)
		})
	}
}

func TestClockSkewTolerance(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	h.idp.mutate = func(_, c map[string]any) {
		c["iat"] = c["iat"].(int64) + 30
		c["nbf"] = c["iat"]
	}
	h.fullLogin()
}

func TestKeyRotationRefreshesJWKS(t *testing.T) {
	old, next := newRSAKey(t, "rsa-1", 0), newRSAKey(t, "rsa-2", 1)
	h := newHarness(t, old)
	h.fullLogin()
	if h.idp.jwksHits.Load() != 1 {
		t.Fatalf("jwks hits = %d", h.idp.jwksHits.Load())
	}

	h.idp.setSigner(next, old, next)
	h.clock.Advance(time.Minute)
	sess := h.fullLogin()
	if h.idp.jwksHits.Load() != 2 {
		t.Fatalf("jwks hits after rotation = %d, want 2", h.idp.jwksHits.Load())
	}
	if sub, err := h.authenticate(sess); err != nil || sub != "user-123" {
		t.Fatalf("Authenticate after rotation = %q, %v", sub, err)
	}

	h.idp.setSigner(newECKey(t, "ec-rogue"), next)
	flow, authURL := h.login("")
	h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, "unknown key")
	if h.idp.jwksHits.Load() != 2 {
		t.Fatalf("jwks refetched within the minimum interval: %d", h.idp.jwksHits.Load())
	}
	h.clock.Advance(time.Minute)
	flow, authURL = h.login("")
	h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, "unknown key")
	if h.idp.jwksHits.Load() != 3 {
		t.Fatalf("jwks hits = %d, want 3", h.idp.jwksHits.Load())
	}
}

func TestDiscoveryIssuerMismatch(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	h.idp.issuer = "https://evil.example"
	rec := serve(h.p.LoginHandler(), http.MethodGet, "/login")
	if rec.Code != http.StatusTeapot || !errors.Is(h.lastErr, ErrProvider) || !strings.Contains(h.lastErr.Error(), "issuer") {
		t.Fatalf("status=%d err=%v", rec.Code, h.lastErr)
	}
}

func TestConcurrentLoginsDiscoverOnce(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	var wg sync.WaitGroup
	states := make([]string, 16)
	for i := range states {
		wg.Go(func() {
			rec := serve(h.p.LoginHandler(), http.MethodGet, "/login")
			u, _ := url.Parse(rec.Header().Get("Location"))
			states[i] = u.Query().Get("state")
		})
	}
	wg.Wait()
	seen := map[string]bool{}
	for _, s := range states {
		if s == "" || seen[s] {
			t.Fatalf("state empty or reused: %q", s)
		}
		seen[s] = true
	}
	if n := h.idp.discoveryHits.Load(); n != 1 {
		t.Fatalf("discovery fetched %d times", n)
	}
}

func TestReturnToRejectsOpenRedirects(t *testing.T) {
	for _, rt := range []string{"//evil.example", "https://evil.example", "/\\evil.example", "evil", "/\r\nSet-Cookie:x", "/\\\\evil.example"} {
		h := newHarness(t, newRSAKey(t, "rsa-1", 0))
		flow, authURL := h.login(rt)
		rec := h.callback(h.authorize(authURL), flow)
		if loc := rec.Header().Get("Location"); loc != "/" {
			t.Fatalf("return_to %q redirected to %q", rt, loc)
		}
	}
}

func TestDefaultErrorStatuses(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	h.p.cfg.errorHandler = nil
	cases := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: x", ErrFlow), http.StatusBadRequest},
		{fmt.Errorf("%w: x", ErrToken), http.StatusUnauthorized},
		{fmt.Errorf("%w: x", auth.ErrForbidden), http.StatusForbidden},
		{fmt.Errorf("%w: x", ErrProvider), http.StatusBadGateway},
		{errors.New("boom"), http.StatusInternalServerError},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		h.p.fail(rec, httptest.NewRequest(http.MethodGet, "/", nil), tc.err)
		if rec.Code != tc.want {
			t.Fatalf("%v -> %d %q", tc.err, rec.Code, rec.Body.String())
		}
	}
}

func TestMapperForbidden(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0), UserMapper(func(context.Context, Claims) (User, error) {
		return User{}, fmt.Errorf("%w: domain not allowed", auth.ErrForbidden)
	}))
	flow, authURL := h.login("")
	h.expectRejected(h.callback(h.authorize(authURL), flow), auth.ErrForbidden, "domain")
}

func TestLogoutRequiresPOST(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	sess := h.fullLogin()
	if rec := serve(h.p.LogoutHandler(), http.MethodGet, "/logout", sess); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET logout = %d", rec.Code)
	}
	if sub, err := h.authenticate(sess); err != nil || sub != "user-123" {
		t.Fatal("GET logout ended the session")
	}
}

func TestForgedSessionCookieRejected(t *testing.T) {
	h := newHarness(t, newRSAKey(t, "rsa-1", 0))
	sess := h.fullLogin()
	forged := *sess
	forged.Value = strings.Repeat("a", 64) + sess.Value[strings.LastIndexByte(sess.Value, '.'):]
	if _, err := h.authenticate(&forged); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("forged cookie: %v", err)
	}
}

func TestDescribeRedactsURLCredentials(t *testing.T) {
	p, err := New(
		Issuer("https://fixture-user:fixture-secret@idp.example.test/auth?key=iss-secret"),
		ClientID("client-1"),
		RedirectURL("https://app.example.test/callback?token=fixture-token"),
		Sessions(auth.MemorySessions()),
		Secret(testSecret),
	)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	d := p.Describe()
	if got := d.Settings["issuer"]; got != "https://idp.example.test/auth" {
		t.Fatalf("issuer = %q, want https://idp.example.test/auth", got)
	}
	if got := d.Settings["redirect_url"]; got != "https://app.example.test/callback" {
		t.Fatalf("redirect_url = %q, want https://app.example.test/callback", got)
	}
	for _, leak := range []string{"fixture-user", "fixture-secret", "iss-secret", "fixture-token", "frag"} {
		for k, v := range d.Settings {
			if strings.Contains(v, leak) {
				t.Fatalf("Describe().Settings[%q] leaked %q: %q", k, leak, v)
			}
		}
	}
}

func TestCredentialRequestsRefuseRedirects(t *testing.T) {
	for _, tc := range []struct {
		path   string
		status int
	}{
		{"/token", http.StatusTemporaryRedirect},
		{"/token", http.StatusFound},
		{"/jwks", http.StatusTemporaryRedirect},
		{"/.well-known/openid-configuration", http.StatusFound},
	} {
		t.Run(fmt.Sprintf("%s %d", tc.path, tc.status), func(t *testing.T) {
			var hits atomic.Int32
			other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hits.Add(1)
				writeJSON(w, http.StatusOK, map[string]string{})
			}))
			defer other.Close()
			h := newHarness(t, newRSAKey(t, "rsa-1", 0))
			var flow *http.Cookie
			var authURL *url.URL
			if tc.path != "/.well-known/openid-configuration" {
				flow, authURL = h.login("")
			}
			h.idp.redirect(tc.path, other.URL+tc.path, tc.status)

			if flow == nil {
				rec := serve(h.p.LoginHandler(), http.MethodGet, "/login")
				if rec.Code != http.StatusTeapot || !errors.Is(h.lastErr, ErrProvider) || !strings.Contains(h.lastErr.Error(), "redirect refused") {
					t.Fatalf("status=%d err=%v", rec.Code, h.lastErr)
				}
			} else {
				h.expectRejected(h.callback(h.authorize(authURL), flow), ErrProvider, "redirect refused")
			}
			if n := hits.Load(); n != 0 {
				t.Fatalf("redirect target received %d requests", n)
			}
		})
	}
}

func TestHTTPClientNotMutated(t *testing.T) {
	client := &http.Client{}
	if _, err := New(Issuer("https://i.example"), ClientID("c"), RedirectURL("https://a.example/cb"),
		Sessions(auth.MemorySessions()), Secret(testSecret), HTTPClient(client)); err != nil {
		t.Fatal(err)
	}
	if client.CheckRedirect != nil {
		t.Fatal("New changed the caller's http.Client")
	}
}

func TestAudiencePolicy(t *testing.T) {
	rsa1 := newRSAKey(t, "rsa-1", 0)
	multi := func(auds ...string) func(_, c map[string]any) {
		return func(_, c map[string]any) {
			c["aud"] = append([]string{testClientID}, auds...)
			c["azp"] = testClientID
		}
	}
	t.Run("untrusted extra audience", func(t *testing.T) {
		h := newHarness(t, rsa1)
		h.idp.mutate = multi("other-api")
		flow, authURL := h.login("")
		h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, `untrusted audience "other-api"`)
	})
	t.Run("one trusted one not", func(t *testing.T) {
		h := newHarness(t, rsa1, TrustedAudiences("api.example"))
		h.idp.mutate = multi("api.example", "other-api")
		flow, authURL := h.login("")
		h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, `untrusted audience "other-api"`)
	})
	t.Run("trusted extra audience", func(t *testing.T) {
		var got Claims
		h := newHarness(t, rsa1, TrustedAudiences("api.example", "web.example"), UserMapper(func(_ context.Context, c Claims) (User, error) {
			got = c
			return User{Subject: c.Subject}, nil
		}))
		h.idp.mutate = multi("api.example", "web.example")
		h.fullLogin()
		if len(got.Audience) != 3 || got.AuthorizedBy != testClientID {
			t.Fatalf("claims: aud=%v azp=%q", got.Audience, got.AuthorizedBy)
		}
	})
	t.Run("trusted audience without client id", func(t *testing.T) {
		h := newHarness(t, rsa1, TrustedAudiences("api.example"))
		h.idp.mutate = func(_, c map[string]any) { c["aud"] = []string{"api.example"}; c["azp"] = testClientID }
		flow, authURL := h.login("")
		h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, "audience mismatch")
	})
}

func TestJWKSMaxAgeEvictsRetiredKey(t *testing.T) {
	retired, current := newRSAKey(t, "rsa-1", 0), newRSAKey(t, "rsa-2", 1)
	h := newHarness(t, retired)
	h.fullLogin()

	h.idp.setSigner(retired, current)
	h.clock.Advance(jwksMaxAge / 2)
	h.fullLogin()
	if n := h.idp.jwksHits.Load(); n != 1 {
		t.Fatalf("jwks hits within max age = %d, want 1", n)
	}

	h.clock.Advance(jwksMaxAge / 2)
	flow, authURL := h.login("")
	h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, "unknown key")
	if n := h.idp.jwksHits.Load(); n != 2 {
		t.Fatalf("jwks hits after max age = %d, want 2", n)
	}
}

func TestJWKSMaxAgePicksUpSameKidRotation(t *testing.T) {
	old, rotated := newRSAKey(t, "rsa-1", 0), newRSAKey(t, "rsa-1", 1)
	h := newHarness(t, old)
	h.fullLogin()

	h.idp.setSigner(rotated, rotated)
	h.clock.Advance(jwksMaxAge - time.Minute)
	flow, authURL := h.login("")
	h.expectRejected(h.callback(h.authorize(authURL), flow), ErrToken, "bad signature")

	h.clock.Advance(time.Minute)
	sess := h.fullLogin()
	if n := h.idp.jwksHits.Load(); n != 2 {
		t.Fatalf("jwks hits = %d, want 2", n)
	}
	if sub, err := h.authenticate(sess); err != nil || sub != "user-123" {
		t.Fatalf("Authenticate after rotation = %q, %v", sub, err)
	}
}
