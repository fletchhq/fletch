package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth"
)

const (
	clientID     = "client-123"
	clientSecret = "very-secret-value"
)

type idp struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	challenges  map[string]string
	tokenForms  []url.Values
	tokenAuth   []string
	userinfo    map[string]any
	emails      []map[string]any
	tokenStatus int
	profileCode int
}

func newIDP(t *testing.T) *idp {
	t.Helper()

	p := &idp{t: t, challenges: map[string]string{}, tokenStatus: 200, profileCode: 200,
		userinfo: map[string]any{"sub": "g-42", "email": "ada@example.com", "email_verified": true, "name": "Ada", "picture": "http://pic"}}
	mux := http.NewServeMux()
	mux.HandleFunc("/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("response_type") != "code" || q.Get("client_id") != clientID || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
			t.Errorf("bad authorize query: %v", q)
		}
		code := fmt.Sprintf("code-%d", len(p.challenges)+1)
		p.mu.Lock()
		p.challenges[code] = q.Get("code_challenge")
		p.mu.Unlock()
		back, _ := url.Parse(q.Get("redirect_uri"))
		bq := back.Query()
		bq.Set("code", code)
		bq.Set("state", q.Get("state"))
		back.RawQuery = bq.Encode()
		http.Redirect(w, r, back.String(), http.StatusFound)
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		p.mu.Lock()
		p.tokenForms = append(p.tokenForms, r.PostForm)
		p.tokenAuth = append(p.tokenAuth, r.Header.Get("Authorization"))
		want := p.challenges[r.PostForm.Get("code")]
		status := p.tokenStatus
		p.mu.Unlock()
		if Challenge(r.PostForm.Get("code_verifier")) != want || want == "" {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		if status != 200 {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "server_error"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-1", "token_type": "Bearer", "expires_in": 3600, "id_token": "ignored"})
	})
	mux.HandleFunc("/userinfo", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at-1" {
			w.WriteHeader(401)
			return
		}
		if p.profileCode != 200 {
			w.WriteHeader(p.profileCode)
			return
		}
		_ = json.NewEncoder(w).Encode(p.userinfo)
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 583231, "login": "octocat", "name": "", "avatar_url": "http://a"})
	})
	mux.HandleFunc("/user/emails", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(p.emails)
	})
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize", "token_endpoint": p.srv.URL + "/token",
			"userinfo_endpoint": p.srv.URL + "/userinfo", "token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *idp) preset() Preset {
	pr := Google()
	pr.Endpoint = Endpoint{AuthURL: p.srv.URL + "/authorize", TokenURL: p.srv.URL + "/token", UserInfoURL: p.srv.URL + "/userinfo"}
	return pr
}

func (p *idp) client(t *testing.T, mutate func(*Config)) *Client {
	t.Helper()

	cfg := Config{Preset: p.preset(), ClientID: clientID, ClientSecret: clientSecret, RedirectURL: "http://localhost/callback"}
	if mutate != nil {
		mutate(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestPKCEChallengeMatchesRFC7636Example(t *testing.T) {
	if got := Challenge("dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"); got != "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM" {
		t.Fatal(got)
	}
	v, _ := NewVerifier()
	if len(v) != 43 {
		t.Fatalf("verifier length %d", len(v))
	}
}

func TestAuthCodeURL(t *testing.T) {
	p := newIDP(t)
	pr := p.preset()
	pr.Endpoint.AuthParams = url.Values{"access_type": {"offline"}}
	c, _ := New(Config{Preset: pr, ClientID: clientID, RedirectURL: "http://localhost/cb", Scopes: []string{"a", "b"}})
	u, _ := url.Parse(c.AuthCodeURL("st", "verifier"))
	q := u.Query()
	if q.Get("state") != "st" || q.Get("scope") != "a b" || q.Get("access_type") != "offline" || q.Get("code_challenge") != Challenge("verifier") ||
		q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != "http://localhost/cb" || q.Get("client_secret") != "" {
		t.Fatalf("%v", q)
	}
	c2, _ := New(Config{Preset: pr, ClientID: clientID, RedirectURL: "http://localhost/cb"})
	if s := mustQuery(c2.AuthCodeURL("s", "v")).Get("scope"); s != "openid email profile" {
		t.Fatalf("preset scopes: %q", s)
	}
}

func mustQuery(raw string) url.Values { u, _ := url.Parse(raw); return u.Query() }

func TestNewValidates(t *testing.T) {
	p := newIDP(t)
	base := Config{Preset: p.preset(), ClientID: clientID, RedirectURL: "http://localhost/cb"}
	cases := map[string]func(*Config){
		"no client id":    func(c *Config) { c.ClientID = "" },
		"http redirect":   func(c *Config) { c.RedirectURL = "http://example.com/cb" },
		"relative":        func(c *Config) { c.RedirectURL = "/cb" },
		"http token url":  func(c *Config) { c.Endpoint.TokenURL = "http://evil.example/token" },
		"http auth url":   func(c *Config) { c.Endpoint.AuthURL = "http://evil.example/auth" },
		"http userinfo":   func(c *Config) { c.Endpoint.UserInfoURL = "http://evil.example/u" },
		"no profile func": func(c *Config) { c.Profile = nil },
		"no preset name":  func(c *Config) { c.Name = "" },
	}
	for name, mut := range cases {
		cfg := base
		mut(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := New(Config{Preset: Google(), ClientID: "x", RedirectURL: "https://app.example.com/cb"}); err != nil {
		t.Fatal(err)
	}
}

func TestExchangeSendsVerifierAndSecret(t *testing.T) {
	p := newIDP(t)
	c := p.client(t, nil)
	verifier, _ := NewVerifier()
	p.challenges["c1"] = Challenge(verifier)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	c.cfg.Now = func() time.Time { return now }
	tok, err := c.Exchange(context.Background(), "c1", verifier)
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "at-1" || !tok.Expiry.Equal(now.Add(time.Hour)) {
		t.Fatalf("%+v", tok)
	}
	f := p.tokenForms[0]
	if f.Get("grant_type") != "authorization_code" || f.Get("code_verifier") != verifier || f.Get("client_secret") != clientSecret || f.Get("client_id") != clientID {
		t.Fatalf("%v", f)
	}
	if _, err := c.Exchange(context.Background(), "c1", "wrong-verifier"); !errors.Is(err, ErrExchange) {
		t.Fatalf("a wrong verifier must fail: %v", err)
	}
	p.tokenStatus = 500
	_, err = c.Exchange(context.Background(), "c1", verifier)
	if !errors.Is(err, ErrExchange) || strings.Contains(err.Error(), clientSecret) {
		t.Fatalf("%v", err)
	}
}

func TestExchangeBasicAuth(t *testing.T) {
	p := newIDP(t)
	c := p.client(t, func(cfg *Config) { cfg.Endpoint.BasicAuth = true })
	v, _ := NewVerifier()
	p.challenges["c"] = Challenge(v)
	if _, err := c.Exchange(context.Background(), "c", v); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.tokenAuth[0], "Basic ") || p.tokenForms[0].Get("client_secret") != "" {
		t.Fatalf("%v %v", p.tokenAuth, p.tokenForms)
	}
}

func TestExchangeRefusesRedirects(t *testing.T) {
	hits := 0
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer target.Close()
	redir := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusTemporaryRedirect))
	defer redir.Close()
	pr := Google()
	pr.Endpoint.TokenURL = redir.URL
	pr.Endpoint.AuthURL = redir.URL
	c, err := New(Config{Preset: pr, ClientID: clientID, ClientSecret: clientSecret, RedirectURL: "http://localhost/cb"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Exchange(context.Background(), "c", "v"); !errors.Is(err, ErrExchange) || hits != 0 {
		t.Fatalf("err=%v hits=%d: the code and secret must not follow a redirect", err, hits)
	}
}

func TestGoogleProfile(t *testing.T) {
	p := newIDP(t)
	c := p.client(t, nil)
	prof, err := c.FetchProfile(context.Background(), Token{AccessToken: "at-1"})
	if err != nil || prof.Subject != "g-42" || prof.Email != "ada@example.com" || !prof.EmailVerified || prof.Name != "Ada" || prof.Provider != "google" {
		t.Fatalf("%+v %v", prof, err)
	}
	if _, err := c.FetchProfile(context.Background(), Token{AccessToken: "bad"}); !errors.Is(err, ErrProfile) {
		t.Fatalf("%v", err)
	}
	p.userinfo = map[string]any{"email": "x@example.com"}
	if _, err := c.FetchProfile(context.Background(), Token{AccessToken: "at-1"}); !errors.Is(err, ErrProfile) {
		t.Fatalf("a profile with no subject must be refused: %v", err)
	}
}

func TestGitHubProfile(t *testing.T) {
	p := newIDP(t)
	gh := GitHub()
	gh.Endpoint.AuthURL = p.srv.URL + "/authorize"
	gh.Endpoint.TokenURL = p.srv.URL + "/token"
	gh.Endpoint.UserInfoURL = p.srv.URL + "/user"
	p.emails = []map[string]any{
		{"email": "other@example.com", "primary": false, "verified": true},
		{"email": "unverified@example.com", "primary": true, "verified": false},
	}
	c, err := New(Config{Preset: gh, ClientID: clientID, RedirectURL: "http://localhost/cb"})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := c.FetchProfile(context.Background(), Token{AccessToken: "at-1"})
	if err != nil || prof.Subject != "583231" || prof.Name != "octocat" || prof.Email != "" || prof.EmailVerified {
		t.Fatalf("%+v %v", prof, err)
	}
	p.emails = append(p.emails, map[string]any{"email": "octo@example.com", "primary": true, "verified": true})
	prof, _ = c.FetchProfile(context.Background(), Token{AccessToken: "at-1"})
	if prof.Email != "octo@example.com" || !prof.EmailVerified || prof.Provider != "github" {
		t.Fatalf("%+v", prof)
	}
	if s := mustQuery(c.AuthCodeURL("s", "v")).Get("scope"); s != "read:user user:email" {
		t.Fatalf("%q", s)
	}
}

func TestOIDCDiscovery(t *testing.T) {
	p := newIDP(t)
	pr, err := OIDC(context.Background(), p.srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pr.Endpoint.AuthURL != p.srv.URL+"/authorize" || !pr.Endpoint.BasicAuth || pr.Name != "oidc" {
		t.Fatalf("%+v", pr)
	}
	c, err := New(Config{Preset: pr, ClientID: clientID, ClientSecret: clientSecret, RedirectURL: "http://localhost/cb"})
	if err != nil {
		t.Fatal(err)
	}
	prof, err := c.FetchProfile(context.Background(), Token{AccessToken: "at-1"})
	if err != nil || prof.Subject != "g-42" || prof.Provider != "oidc" {
		t.Fatalf("%+v %v", prof, err)
	}
	if _, err := OIDC(context.Background(), "http://example.com", nil); err == nil {
		t.Fatal("plain http issuer accepted")
	}
	liar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"issuer":"https://other.example","authorization_endpoint":"https://a","token_endpoint":"https://t","userinfo_endpoint":"https://u"}`)
	}))
	defer liar.Close()
	if _, err := OIDC(context.Background(), liar.URL, nil); !errors.Is(err, ErrProvider) {
		t.Fatalf("issuer mismatch: %v", err)
	}
	nopkce := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"issuer":"http://%s","authorization_endpoint":"https://a","token_endpoint":"https://t","userinfo_endpoint":"https://u","code_challenge_methods_supported":["plain"]}`, r.Host)
	}))
	defer nopkce.Close()
	if _, err := OIDC(context.Background(), nopkce.URL, nil); !errors.Is(err, ErrProvider) {
		t.Fatalf("no S256: %v", err)
	}
}

type browser struct {
	t      *testing.T
	client *http.Client
	app    *httptest.Server
}

func newBrowser(t *testing.T, app *httptest.Server) *browser {
	t.Helper()

	jar, _ := cookiejar.New(nil)
	return &browser{t: t, app: app, client: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

// follow performs GET target and follows redirects by hand until the app's callback answers.
func (b *browser) follow(target string, max int) (*http.Response, []string) {
	var hops []string
	for i := 0; i < max; i++ {
		resp, err := b.client.Get(target)
		if err != nil {
			b.t.Fatal(err)
		}
		hops = append(hops, target)
		loc := resp.Header.Get("Location")
		if resp.StatusCode/100 != 3 || loc == "" || strings.Contains(target, "/callback?") {
			return resp, hops
		}
		resp.Body.Close()
		u, _ := url.Parse(target)
		next, _ := u.Parse(loc)
		target = next.String()
	}
	b.t.Fatal("too many redirects")
	return nil, nil
}

type appHarness struct {
	login *Login
	store auth.SessionStore
	srv   *httptest.Server
}

func newApp(t *testing.T, p *idp, mutate func(*Config), opts ...LoginOption) *appHarness {
	t.Helper()

	h := &appHarness{store: auth.MemorySessions()}
	mux := http.NewServeMux()
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	c := p.client(t, func(cfg *Config) {
		cfg.RedirectURL = h.srv.URL + "/callback"
		if mutate != nil {
			mutate(cfg)
		}
	})
	l, err := NewLogin(c, h.store, []byte(strings.Repeat("k", 32)), append([]LoginOption{Secure(false)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	h.login = l
	mux.Handle("/login", l.LoginHandler())
	mux.Handle("/callback", l.CallbackHandler())
	mux.Handle("/logout", l.LogoutHandler())
	mux.Handle("/me", auth.SessionMiddleware(l)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := auth.User(r.Context()); ok {
			fmt.Fprint(w, u)
			return
		}
		http.Error(w, "anon", http.StatusUnauthorized)
	})))
	return h
}

func (b *browser) me(h *appHarness) (int, string) {
	resp, err := b.client.Get(h.srv.URL + "/me")
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 256)
	n, _ := resp.Body.Read(buf)
	return resp.StatusCode, strings.TrimSpace(string(buf[:n]))
}

func TestFullLoginFlow(t *testing.T) {
	p := newIDP(t)
	h := newApp(t, p, nil)
	b := newBrowser(t, h.srv)
	resp, hops := b.follow(h.srv.URL+"/login?return_to=/dashboard", 6)
	if resp.StatusCode != 303 || resp.Header.Get("Location") != "/dashboard" {
		t.Fatalf("final %d %s via %v", resp.StatusCode, resp.Header.Get("Location"), hops)
	}
	if len(hops) != 3 || !strings.Contains(hops[2], "/callback?") {
		t.Fatalf("hops %v", hops)
	}
	if code, body := b.me(h); code != 200 || body != "google:g-42" {
		t.Fatalf("%d %q", code, body)
	}
	if len(p.challenges) != 1 || len(p.tokenForms) != 1 {
		t.Fatal("one authorization, one exchange")
	}
	sess, err := h.login.cookie.AuthenticateSession(&http.Request{Header: http.Header{"Cookie": {cookieHeader(b, h.srv.URL)}}})
	if err != nil || sess.Data["email"] != "ada@example.com" || sess.Data["name"] != "Ada" || sess.Data["email_verified"] != "true" {
		t.Fatalf("%+v %v", sess, err)
	}
	req, _ := http.NewRequest("POST", h.srv.URL+"/logout", nil)
	lr, err := b.client.Do(req)
	if err != nil || lr.StatusCode != 303 {
		t.Fatalf("%v %v", lr, err)
	}
	if code, _ := b.me(h); code != 401 {
		t.Fatalf("session survived logout: %d", code)
	}
	if gr, _ := b.client.Get(h.srv.URL + "/logout"); gr.StatusCode != 405 {
		t.Fatalf("GET logout: %d", gr.StatusCode)
	}
}

func cookieHeader(b *browser, rawURL string) string {
	u, _ := url.Parse(rawURL)
	var parts []string
	for _, c := range b.client.Jar.Cookies(u) {
		parts = append(parts, c.Name+"="+c.Value)
	}
	return strings.Join(parts, "; ")
}

func TestCallbackRejections(t *testing.T) {
	p := newIDP(t)
	h := newApp(t, p, nil)
	b := newBrowser(t, h.srv)
	get := func(target string) int {
		resp, err := b.client.Get(target)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := get(h.srv.URL + "/callback?code=x&state=y"); c != 400 {
		t.Fatalf("no flow cookie: %d", c)
	}
	start := func() url.Values {
		resp, err := b.client.Get(h.srv.URL + "/login")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return mustQuery(resp.Header.Get("Location"))
	}
	q := start()
	if c := get(h.srv.URL + "/callback?code=x&state=forged"); c != 400 {
		t.Fatalf("state mismatch: %d", c)
	}
	if c := get(h.srv.URL + "/callback?code=x&state=" + q.Get("state")); c != 400 {
		t.Fatalf("the flow cookie is single-use: %d", c)
	}
	q = start()
	if c := get(h.srv.URL + "/callback?error=access_denied&state=" + q.Get("state")); c != 403 {
		t.Fatalf("provider error: %d", c)
	}
	q = start()
	if c := get(h.srv.URL + "/callback?state=" + q.Get("state")); c != 400 {
		t.Fatalf("missing code: %d", c)
	}
	q = start()
	if c := get(h.srv.URL + "/callback?code=unknown&state=" + q.Get("state")); c != 502 {
		t.Fatalf("bad code: %d", c)
	}
	if code, _ := b.me(h); code != 401 {
		t.Fatal("a failed login created a session")
	}
	req, _ := http.NewRequest("POST", h.srv.URL+"/callback", nil)
	if resp, _ := b.client.Do(req); resp.StatusCode != 405 {
		t.Fatalf("%d", resp.StatusCode)
	}
}

func TestForgedAndExpiredFlowCookie(t *testing.T) {
	p := newIDP(t)
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	h := newApp(t, p, func(c *Config) { c.Now = func() time.Time { return now } })
	b := newBrowser(t, h.srv)
	resp, _ := b.client.Get(h.srv.URL + "/login")
	resp.Body.Close()
	state := mustQuery(resp.Header.Get("Location")).Get("state")
	now = now.Add(11 * time.Minute)
	r2, _ := b.client.Get(h.srv.URL + "/callback?code=x&state=" + state)
	r2.Body.Close()
	if r2.StatusCode != 400 {
		t.Fatalf("expired flow: %d", r2.StatusCode)
	}
	req, _ := http.NewRequest("GET", h.srv.URL+"/callback?code=x&state=s", nil)
	req.AddCookie(&http.Cookie{Name: "fletch_oauth_flow", Value: "eyJzIjoicyJ9.forged"})
	r3, _ := http.DefaultClient.Do(req)
	r3.Body.Close()
	if r3.StatusCode != 400 {
		t.Fatalf("forged flow: %d", r3.StatusCode)
	}
}

func TestReturnToMustBeLocal(t *testing.T) {
	p := newIDP(t)
	h := newApp(t, p, nil)
	for _, rt := range []string{"//evil.example", "https://evil.example", `/\evil.example`, "relative"} {
		b := newBrowser(t, h.srv)
		resp, _ := b.follow(h.srv.URL+"/login?return_to="+url.QueryEscape(rt), 6)
		if resp.Header.Get("Location") != "/" {
			t.Errorf("return_to %q -> %q", rt, resp.Header.Get("Location"))
		}
	}
}

func TestMapProfileCanRefuseAndCustomize(t *testing.T) {
	p := newIDP(t)
	p.userinfo["email_verified"] = false
	h := newApp(t, p, nil, MapProfile(func(ctx context.Context, pr Profile) (User, error) {
		if !pr.EmailVerified {
			return User{}, fmt.Errorf("%w: unverified email", auth.ErrForbidden)
		}
		return User{Subject: pr.Email}, nil
	}))
	b := newBrowser(t, h.srv)
	resp, _ := b.follow(h.srv.URL+"/login", 6)
	if resp.StatusCode != 403 {
		t.Fatalf("%d", resp.StatusCode)
	}
	p.userinfo["email_verified"] = true
	b = newBrowser(t, h.srv)
	b.follow(h.srv.URL+"/login", 6)
	if code, body := b.me(h); code != 200 || body != "ada@example.com" {
		t.Fatalf("%d %q", code, body)
	}
}

func TestNewLoginValidation(t *testing.T) {
	p := newIDP(t)
	c := p.client(t, nil)
	store := auth.MemorySessions()
	if _, err := NewLogin(c, nil, []byte(strings.Repeat("k", 32))); err == nil {
		t.Error("nil store accepted")
	}
	if _, err := NewLogin(c, store, []byte("short")); err == nil {
		t.Error("short secret accepted")
	}
	if _, err := NewLogin(c, store, []byte(strings.Repeat("k", 32)), PostLogoutURL("https://evil.example")); err == nil {
		t.Error("non-local post-logout accepted")
	}
}

func TestDescribeRedactsSecrets(t *testing.T) {
	p := newIDP(t)
	h := newApp(t, p, nil)
	d := h.login.Describe()
	for k, v := range d.Settings {
		if strings.Contains(v, clientSecret) || strings.Contains(v, strings.Repeat("k", 32)) {
			t.Fatalf("%s leaks: %q", k, v)
		}
	}
	if d.Provider != "auth.oauth" || d.Settings["client_secret"] != auth.Redacted || d.Settings["pkce"] != "S256" {
		t.Fatalf("%+v", d)
	}
}
