package oauth

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/fletchhq/fletch/auth"
)

type regHarness struct {
	t   *testing.T
	reg *Registry
	srv *httptest.Server
	idp map[string]*idp

	mu       sync.Mutex
	links    []string
	unlinks  []string
	linkErr  error
	unlinkEr error
}

func newRegHarness(t *testing.T, names []string, opts ...RegistryOption) *regHarness {
	t.Helper()

	h := &regHarness{t: t, idp: map[string]*idp{}}
	mux := http.NewServeMux()
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	all := append([]RegistryOption{
		WithLoginOptions(Secure(false)),
		OnLink(func(_ context.Context, user string, p Profile) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.links = append(h.links, user+"+"+p.Provider+":"+p.Subject)
			return h.linkErr
		}),
		OnUnlink(func(_ context.Context, user, provider string) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.unlinkEr != nil {
				return h.unlinkEr
			}
			h.unlinks = append(h.unlinks, user+"-"+provider)
			return nil
		}),
	}, opts...)
	reg, err := NewRegistry(auth.MemorySessions(), []byte(strings.Repeat("k", 32)), all...)
	if err != nil {
		t.Fatal(err)
	}
	h.reg = reg
	for _, n := range names {
		p := newIDP(t)
		h.idp[n] = p
		c := p.client(t, func(cfg *Config) {
			cfg.Name = n
			cfg.RedirectURL = h.srv.URL + "/auth/" + n + "/callback"
		})
		if err := reg.Add(c); err != nil {
			t.Fatal(err)
		}
	}
	reg.Mount(mux)
	mux.Handle("/me", auth.SessionMiddleware(reg)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, ok := auth.User(r.Context()); ok {
			fmt.Fprint(w, u)
			return
		}
		http.Error(w, "anon", http.StatusUnauthorized)
	})))
	return h
}

func (h *regHarness) browser() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (h *regHarness) send(b *http.Client, method, path string, form url.Values, hdr map[string]string) *http.Response {
	h.t.Helper()

	var body *strings.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	} else {
		body = strings.NewReader("")
	}
	req, err := http.NewRequest(method, h.srv.URL+path, body)
	if err != nil {
		h.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := b.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func (h *regHarness) same() map[string]string { return map[string]string{"Origin": h.srv.URL} }

// start begins a flow, lets the fake provider authorize it, and returns the
// callback URL the browser would be sent back to.
func (h *regHarness) start(b *http.Client, method, path string, hdr map[string]string) string {
	h.t.Helper()

	resp := h.send(b, method, path, nil, hdr)
	if resp.StatusCode != http.StatusSeeOther {
		h.t.Fatalf("%s %s: %d", method, path, resp.StatusCode)
	}
	authz, err := b.Get(resp.Header.Get("Location"))
	if err != nil {
		h.t.Fatal(err)
	}
	authz.Body.Close()
	return authz.Header.Get("Location")
}

func (h *regHarness) me(b *http.Client) (int, string) {
	h.t.Helper()

	resp, err := b.Get(h.srv.URL + "/me")
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 256)
	n, _ := resp.Body.Read(buf)
	return resp.StatusCode, strings.TrimSpace(string(buf[:n]))
}

func (h *regHarness) get(b *http.Client, rawURL string) int {
	h.t.Helper()

	resp, err := b.Get(rawURL)
	if err != nil {
		h.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func (h *regHarness) signIn(b *http.Client, provider string) {
	h.t.Helper()

	cb := h.start(b, http.MethodGet, "/auth/"+provider, nil)
	if got := h.get(b, cb); got != http.StatusSeeOther {
		h.t.Fatalf("callback: %d", got)
	}
	if code, who := h.me(b); code != 200 || who != provider+":g-42" {
		h.t.Fatalf("session: %d %q", code, who)
	}
}

func TestRegistryLoginFlow(t *testing.T) {
	h := newRegHarness(t, []string{"github", "google"})
	b := h.browser()
	h.signIn(b, "github")
	b2 := h.browser()
	h.signIn(b2, "google")
	if len(h.links) != 0 {
		t.Fatalf("login triggered OnLink: %v", h.links)
	}
}

func TestRegistryUnknownProviderAndRoutes(t *testing.T) {
	h := newRegHarness(t, []string{"github"})
	b := h.browser()
	for method, paths := range map[string][]string{
		http.MethodGet:  {"/auth/nope", "/auth/nope/callback", "/auth/github/other", "/auth/github/a/b", "/auth/", "/auth/GitHub"},
		http.MethodPost: {"/auth/nope/link", "/auth/nope/unlink"},
	} {
		for _, p := range paths {
			if got := h.send(b, method, p, nil, h.same()).StatusCode; got != http.StatusNotFound {
				t.Errorf("%s %s: %d, want 404", method, p, got)
			}
		}
	}
	if got := h.send(b, http.MethodPost, "/auth/github", nil, nil).StatusCode; got != http.StatusMethodNotAllowed {
		t.Errorf("POST login start: %d", got)
	}
	if got := h.send(b, http.MethodGet, "/auth/github/link", nil, h.same()).StatusCode; got != http.StatusMethodNotAllowed {
		t.Errorf("GET link: %d", got)
	}
	if got := h.send(b, http.MethodPost, "/auth/github/callback", url.Values{}, nil).StatusCode; got != http.StatusMethodNotAllowed {
		t.Errorf("POST callback for a query provider: %d", got)
	}
}

func TestRegistryCrossProviderStateConfusion(t *testing.T) {
	h := newRegHarness(t, []string{"github", "google"})
	b := h.browser()
	cb := h.start(b, http.MethodGet, "/auth/github", nil)
	u, _ := url.Parse(cb)
	confused := h.srv.URL + "/auth/google/callback?" + u.RawQuery
	if got := h.get(b, confused); got != http.StatusBadRequest {
		t.Fatalf("github state at google callback: %d", got)
	}
	if code, _ := h.me(b); code == 200 {
		t.Fatal("session started by a cross-provider callback")
	}
	if got := h.get(b, cb); got != http.StatusBadRequest {
		t.Fatalf("flow cookie survived a failed callback: %d", got)
	}
	if n := len(h.idp["google"].tokenForms); n != 0 {
		t.Fatalf("google token endpoint was called %d times", n)
	}
}

func TestRegistryIntentConfusion(t *testing.T) {
	h := newRegHarness(t, []string{"github", "google"})

	// A link started by user A cannot be finished while signed out.
	a := h.browser()
	h.signIn(a, "google")
	cb := h.start(a, http.MethodPost, "/auth/github/link", h.same())
	out := h.browser()
	if got := h.get(out, cb); got != http.StatusBadRequest {
		t.Fatalf("link callback without flow cookie: %d", got)
	}
	var flow *http.Cookie
	u, _ := url.Parse(h.srv.URL)
	for _, c := range a.Jar.Cookies(u) {
		if c.Name == h.reg.cfg.flowCookie {
			flow = c
		}
	}
	if flow == nil {
		t.Fatal("no flow cookie")
	}
	withFlow := func(session ...*http.Cookie) *http.Client {
		jar, _ := cookiejar.New(nil)
		jar.SetCookies(u, append([]*http.Cookie{flow}, session...))
		return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if got := h.get(withFlow(), cb); got != http.StatusUnauthorized {
		t.Fatalf("link flow completed signed out: %d", got)
	}

	// ...nor by a different signed-in user.
	h.idp["google"].mu.Lock()
	h.idp["google"].userinfo["sub"] = "g-43"
	h.idp["google"].mu.Unlock()
	other := h.browser()
	otherCB := h.start(other, http.MethodGet, "/auth/google", nil)
	h.get(other, otherCB)
	var otherSession []*http.Cookie
	for _, c := range other.Jar.Cookies(u) {
		if c.Name != h.reg.cfg.flowCookie {
			otherSession = append(otherSession, c)
		}
	}
	if code, who := h.me(other); code != 200 || who != "google:g-43" {
		t.Fatalf("other user: %d %q", code, who)
	}
	if got := h.get(withFlow(otherSession...), cb); got != http.StatusBadRequest {
		t.Fatalf("link flow completed by another user: %d", got)
	}
	if len(h.links) != 0 {
		t.Fatalf("OnLink ran: %v", h.links)
	}

	// A login flow completed while signed in is still a login: it never links.
	h.idp["google"].mu.Lock()
	h.idp["google"].userinfo["sub"] = "g-42"
	h.idp["google"].mu.Unlock()
	loginCB := h.start(a, http.MethodGet, "/auth/github", nil)
	if got := h.get(a, loginCB); got != http.StatusSeeOther {
		t.Fatalf("login callback: %d", got)
	}
	if len(h.links) != 0 {
		t.Fatalf("login flow linked: %v", h.links)
	}

	// The intent is signed into the flow cookie: flipping it breaks the MAC.
	cbLogin := h.start(a, http.MethodGet, "/auth/github", nil)
	var tampered *http.Cookie
	for _, c := range a.Jar.Cookies(u) {
		if c.Name == h.reg.cfg.flowCookie {
			payload, mac, _ := strings.Cut(c.Value, ".")
			b, _ := base64Decode(payload)
			forged := strings.Replace(string(b), `"i":"login"`, `"i":"link","u":"google:g-42"`, 1)
			if forged == string(b) {
				t.Fatal("intent not found in flow payload")
			}
			tampered = &http.Cookie{Name: c.Name, Value: base64Encode([]byte(forged)) + "." + mac}
		}
	}
	jar, _ := cookiejar.New(nil)
	jar.SetCookies(u, []*http.Cookie{tampered})
	if got := h.get(&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, cbLogin); got != http.StatusBadRequest {
		t.Fatalf("tampered intent: %d", got)
	}
	if len(h.links) != 0 {
		t.Fatalf("OnLink ran: %v", h.links)
	}
}

func TestRegistryLinkAndUnlink(t *testing.T) {
	h := newRegHarness(t, []string{"github", "google"})
	b := h.browser()
	h.signIn(b, "google")

	cb := h.start(b, http.MethodPost, "/auth/github/link", h.same())
	if got := h.get(b, cb); got != http.StatusSeeOther {
		t.Fatalf("link callback: %d", got)
	}
	if len(h.links) != 1 || h.links[0] != "google:g-42+github:g-42" {
		t.Fatalf("links: %v", h.links)
	}
	if code, who := h.me(b); code != 200 || who != "google:g-42" {
		t.Fatalf("link replaced the session: %d %q", code, who)
	}

	resp := h.send(b, http.MethodPost, "/auth/github/unlink", url.Values{"return_to": {"/settings"}}, h.same())
	if resp.StatusCode != http.StatusSeeOther || resp.Header.Get("Location") != "/settings" {
		t.Fatalf("unlink: %d %s", resp.StatusCode, resp.Header.Get("Location"))
	}
	if len(h.unlinks) != 1 || h.unlinks[0] != "google:g-42-github" {
		t.Fatalf("unlinks: %v", h.unlinks)
	}
	resp = h.send(b, http.MethodPost, "/auth/github/unlink", url.Values{"return_to": {"//evil.example"}}, h.same())
	if resp.Header.Get("Location") != "/" {
		t.Fatalf("open redirect: %s", resp.Header.Get("Location"))
	}

	h.unlinkEr = fmt.Errorf("%w: last sign-in method", auth.ErrForbidden)
	n := len(h.unlinks)
	if got := h.send(b, http.MethodPost, "/auth/github/unlink", nil, h.same()).StatusCode; got != http.StatusForbidden || len(h.unlinks) != n {
		t.Fatalf("guard: %d", got)
	}

	h.linkErr = fmt.Errorf("%w: identity belongs to another account", auth.ErrForbidden)
	cb = h.start(b, http.MethodPost, "/auth/github/link", h.same())
	if got := h.get(b, cb); got != http.StatusForbidden {
		t.Fatalf("OnLink refusal: %d", got)
	}
}

func TestRegistryLinkUnlinkRejections(t *testing.T) {
	h := newRegHarness(t, []string{"github", "google"})
	anon := h.browser()
	for _, p := range []string{"/auth/github/link", "/auth/github/unlink"} {
		if got := h.send(anon, http.MethodPost, p, nil, h.same()).StatusCode; got != http.StatusUnauthorized {
			t.Errorf("anonymous %s: %d", p, got)
		}
	}

	b := h.browser()
	h.signIn(b, "google")
	for _, p := range []string{"/auth/github/link", "/auth/github/unlink"} {
		cases := map[string]map[string]string{
			"no origin":         nil,
			"cross origin":      {"Origin": "https://evil.example"},
			"null origin":       {"Origin": "null"},
			"cross-site fetch":  {"Sec-Fetch-Site": "cross-site", "Origin": h.srv.URL},
			"same-site subdoms": {"Sec-Fetch-Site": "same-site"},
		}
		for name, hdr := range cases {
			if got := h.send(b, http.MethodPost, p, nil, hdr).StatusCode; got != http.StatusForbidden {
				t.Errorf("%s %s: %d", name, p, got)
			}
		}
		if got := h.send(b, http.MethodPost, p, nil, map[string]string{"Sec-Fetch-Site": "same-origin"}).StatusCode; got != http.StatusSeeOther {
			t.Errorf("same-origin fetch metadata %s: %d", p, got)
		}
	}
	if len(h.unlinks) != 1 {
		t.Fatalf("only the one allowed unlink may run: %v", h.unlinks)
	}
}

func TestRegistryCustomCSRFAndReauth(t *testing.T) {
	var csrfOK, reauthOK bool
	var reauthUser string
	h := newRegHarness(t, []string{"github", "google"},
		CheckCSRF(func(*http.Request) error {
			if !csrfOK {
				return errors.New("bad token")
			}
			return nil
		}),
		RequireReauth(func(_ *http.Request, user string) error {
			reauthUser = user
			if !reauthOK {
				return errors.New("stale")
			}
			return nil
		}),
	)
	b := h.browser()
	h.signIn(b, "google")
	for _, p := range []string{"/auth/github/link", "/auth/github/unlink"} {
		csrfOK, reauthOK = false, true
		if got := h.send(b, http.MethodPost, p, nil, h.same()).StatusCode; got != http.StatusForbidden {
			t.Errorf("csrf hook failure %s: %d", p, got)
		}
		csrfOK, reauthOK = true, false
		if got := h.send(b, http.MethodPost, p, nil, nil).StatusCode; got != http.StatusForbidden {
			t.Errorf("reauth hook failure %s: %d", p, got)
		}
	}
	if len(h.unlinks) != 0 {
		t.Fatalf("unlink ran: %v", h.unlinks)
	}
	csrfOK, reauthOK = true, true
	if got := h.send(b, http.MethodPost, "/auth/github/unlink", nil, nil).StatusCode; got != http.StatusSeeOther || reauthUser != "google:g-42" {
		t.Fatalf("hooks passing: %d user=%q", got, reauthUser)
	}
}

func TestRegistryLinkRoutesNeedHooks(t *testing.T) {
	reg, err := NewRegistry(auth.MemorySessions(), []byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	p := newIDP(t)
	c := p.client(t, func(cfg *Config) { cfg.RedirectURL = "http://localhost/auth/google/callback" })
	if err := reg.Add(c); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/auth/google/link", "/auth/google/unlink"} {
		rec := httptest.NewRecorder()
		reg.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s without hook: %d", path, rec.Code)
		}
	}
}

func TestRegistryBasePathAndValidation(t *testing.T) {
	h := newRegHarness(t, []string{"github"}, BasePath("/oauth/"))
	b := h.browser()
	if got := h.send(b, http.MethodGet, "/oauth/github", nil, nil).StatusCode; got != http.StatusSeeOther {
		t.Fatalf("custom base: %d", got)
	}
	if got := h.send(b, http.MethodGet, "/auth/github", nil, nil).StatusCode; got != http.StatusNotFound {
		t.Fatalf("default base still served: %d", got)
	}
	if h.reg.Pattern() != "/oauth/" {
		t.Fatalf("pattern %q", h.reg.Pattern())
	}

	secret := []byte(strings.Repeat("k", 32))
	if _, err := NewRegistry(nil, secret); err == nil {
		t.Error("nil store accepted")
	}
	if _, err := NewRegistry(auth.MemorySessions(), []byte("short")); err == nil {
		t.Error("short secret accepted")
	}
	if _, err := NewRegistry(auth.MemorySessions(), secret, BasePath("//evil.example")); err == nil {
		t.Error("protocol-relative base accepted")
	}
	if _, err := NewRegistry(auth.MemorySessions(), secret, BasePath("auth")); err == nil {
		t.Error("relative base accepted")
	}
	for _, u := range []string{"https://evil.example", "//evil.example"} {
		if _, err := NewRegistry(auth.MemorySessions(), secret, WithLoginOptions(PostLogoutURL(u))); err == nil {
			t.Errorf("post-logout %q accepted", u)
		}
	}
	p := newIDP(t)
	reg, _ := NewRegistry(auth.MemorySessions(), secret)
	if err := reg.Add(p.client(t, func(c *Config) { c.Name = "Bad/Name" })); err == nil {
		t.Error("bad provider name accepted")
	}
	ok := p.client(t, nil)
	if err := reg.Add(ok); err != nil {
		t.Fatal(err)
	}
	if err := reg.Add(ok); err == nil {
		t.Error("duplicate provider accepted")
	}
	if d := reg.Describe(); d.Settings["providers"] != "google" || d.Settings["signing_key"] != auth.Redacted {
		t.Errorf("describe: %+v", d)
	}
}

func TestRegistryLogout(t *testing.T) {
	h := newRegHarness(t, []string{"github"})
	h.reg.cfg.postLogout = "/bye"
	b := h.browser()
	h.signIn(b, "github")
	rec := httptest.NewRecorder()
	h.reg.LogoutHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/logout", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET logout: %d", rec.Code)
	}
	u, _ := url.Parse(h.srv.URL)
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	for _, c := range b.Jar.Cookies(u) {
		req.AddCookie(c)
	}
	rec = httptest.NewRecorder()
	h.reg.LogoutHandler().ServeHTTP(rec, req)
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/bye" {
		t.Fatalf("logout: %d %s", rec.Code, rec.Header().Get("Location"))
	}
}

func base64Decode(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }
func base64Encode(b []byte) string          { return base64.RawURLEncoding.EncodeToString(b) }
