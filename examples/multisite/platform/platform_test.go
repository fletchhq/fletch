package platform_test

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/handoff"
	"github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/domains/memstore"
	"github.com/fletchhq/fletch/examples/multisite/platform"
)

const askToken = "test-ask-token"

type site struct {
	t     *testing.T
	p     *platform.Platform
	store *memstore.Store
}

func newSite(t *testing.T) *site {
	t.Helper()
	store := memstore.New(platform.DemoDomains(time.Now())...)
	p, err := platform.New(platform.Config{
		Domains:       store,
		AskToken:      askToken,
		HandoffSecret: []byte("test-handoff-secret-0123456789abcdef"),
		SessionSecret: []byte("test-session-secret-0123456789abcdef"),
		CSRFSecret:    []byte("test-csrf-secret-0123456789abcdefgh"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return &site{t: t, p: p, store: store}
}

// setState moves a domain to state, as a verification job would, and
// drops it from the resolver cache, as the domains.changed subscription
// would.
func (s *site) setState(host string, state domains.State) {
	s.t.Helper()
	d, err := s.store.Lookup(context.Background(), host)
	if err != nil {
		s.t.Fatal(err)
	}
	d.State = state
	if err := s.store.Save(context.Background(), d); err != nil {
		s.t.Fatal(err)
	}
	s.p.Resolver.Invalidate(host)
}

type response struct {
	code   int
	body   string
	header http.Header
	resp   *http.Response
}

// browser sends requests straight to the app's handler with the Host of
// each URL, keeping cookies the way a browser would.
type browser struct {
	s   *site
	jar *cookiejar.Jar
}

func (s *site) browser() *browser {
	jar, err := cookiejar.New(nil)
	if err != nil {
		s.t.Fatal(err)
	}
	return &browser{s: s, jar: jar}
}

func (b *browser) do(method, rawURL string, form url.Values, hdr ...string) response {
	b.s.t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		b.s.t.Fatal(err)
	}
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, rawURL, body)
	req.Host = u.Host
	req.RemoteAddr = "203.0.113.9:4000"
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", u.Scheme+"://"+u.Host)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		if hdr[i] == "RemoteAddr" {
			req.RemoteAddr = hdr[i+1]
			continue
		}
		req.Header.Set(hdr[i], hdr[i+1])
	}
	for _, c := range b.jar.Cookies(u) {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	b.s.p.App.Handler().ServeHTTP(rec, req)
	res := rec.Result()
	b.jar.SetCookies(u, res.Cookies())
	return response{code: rec.Code, body: rec.Body.String(), header: rec.Header(), resp: res}
}

func (b *browser) get(rawURL string, hdr ...string) response {
	b.s.t.Helper()
	return b.do(http.MethodGet, rawURL, nil, hdr...)
}

func TestBrandsAreIsolatedWithTheirOwnAssets(t *testing.T) {
	s := newSite(t)
	b := s.browser()
	a := b.get("https://brand-a.test/")
	bb := b.get("https://BRAND-B.test:443/")
	if a.code != 200 || !strings.Contains(a.body, "<h1>Brand A</h1>") || !strings.Contains(a.body, `href="/assets/site.a7c1.css"`) {
		t.Fatalf("brand-a = %d %s", a.code, a.body)
	}
	if bb.code != 200 || !strings.Contains(bb.body, "<h1>Brand B</h1>") || !strings.Contains(bb.body, `href="/assets/site.b3d9.css"`) {
		t.Fatalf("brand-b = %d %s", bb.code, bb.body)
	}
	if r := b.get("https://brand-a.test/assets/site.a7c1.css"); r.code != 200 || !strings.Contains(r.body, "Georgia") {
		t.Errorf("brand-a css = %d %q", r.code, r.body)
	}
	if r := b.get("https://brand-b.test/assets/site.a7c1.css"); r.code != 404 {
		t.Errorf("brand-a css on brand-b = %d, want 404", r.code)
	}
	if r := b.get("https://brand-a.test/assets/site.b3d9.css"); r.code != 404 {
		t.Errorf("brand-b css on brand-a = %d, want 404", r.code)
	}
	tenant := b.get("https://acme.platform.test/")
	if !strings.Contains(tenant.body, `href="/assets/site.p0e4.css"`) {
		t.Errorf("tenant page does not use the platform bundle: %s", tenant.body)
	}
	if r := b.get("https://acme.platform.test/assets/site.p0e4.css"); r.code != 200 {
		t.Errorf("platform css on a tenant host = %d", r.code)
	}
	if r := b.get("https://unknown.test/"); r.code != 404 {
		t.Errorf("unknown host = %d, want 404", r.code)
	}
}

func TestAdminOnlyOnTheAdminHost(t *testing.T) {
	s := newSite(t)
	b := s.browser()
	r := b.get("https://admin.platform.test/admin")
	if r.code == 404 {
		t.Fatalf("admin host /admin = 404")
	}
	for _, host := range []string{"brand-a.test", "brand-b.test", "acme.platform.test", "auth.platform.test", "custom.shop.test"} {
		if r := b.get("https://" + host + "/admin"); r.code != 404 {
			t.Errorf("%s/admin = %d, want 404", host, r.code)
		}
	}

	signIn(t, b, "ann", "admin.platform.test", "/admin")
	r = b.get("https://admin.platform.test/admin")
	if r.code != 200 {
		t.Fatalf("signed-in staff on the admin host = %d %s", r.code, r.body)
	}
	if r := b.get("https://brand-a.test/admin"); r.code != 404 {
		t.Errorf("brand-a.test/admin with a staff session = %d, want 404", r.code)
	}

	bob := s.browser()
	if r := tryHandoff(t, bob, "bob", "admin.platform.test", "/admin"); r.code != 403 {
		t.Errorf("a customer handing off to the admin host = %d, want 403", r.code)
	}
}

func TestTenantSubdomains(t *testing.T) {
	s := newSite(t)
	b := s.browser()
	r := b.get("https://acme.platform.test/")
	if r.code != 200 || !strings.Contains(r.body, "<h1>Acme Outfitters</h1>") {
		t.Fatalf("acme = %d %s", r.code, r.body)
	}
	if !strings.Contains(r.body, `href="https://acme.platform.test/products/1"`) {
		t.Errorf("AbsURL link missing: %s", r.body)
	}
	r = b.get("https://globex.platform.test/products/2")
	if r.code != 200 || !strings.Contains(r.body, "Globex: product 2") {
		t.Errorf("globex product = %d %s", r.code, r.body)
	}
	if r := b.get("https://nobody.platform.test/"); r.code != 404 {
		t.Errorf("unknown tenant = %d, want 404", r.code)
	}
	if r := b.get("https://a.b.platform.test/"); r.code != 404 {
		t.Errorf("two-label tenant = %d, want 404", r.code)
	}
}

func TestForwardedProtoIsTrustedOnlyFromPrivatePeers(t *testing.T) {
	s := newSite(t)
	b := s.browser()
	r := b.get("http://acme.platform.test/", "RemoteAddr", "10.0.0.5:5000", "X-Forwarded-Proto", "https")
	if !strings.Contains(r.body, "Forwarded scheme: https.") {
		t.Errorf("trusted proxy: %s", r.body)
	}
	r = b.get("http://acme.platform.test/", "X-Forwarded-Proto", "https")
	if !strings.Contains(r.body, "Forwarded scheme: untrusted.") {
		t.Errorf("public peer spoofing X-Forwarded-Proto was trusted: %s", r.body)
	}
}

func ask(b *browser, domain string, token string) int {
	hdr := []string{}
	if token != "" {
		hdr = append(hdr, "X-Ship-Ask-Token", token)
	}
	return b.get("https://127.0.0.1/_fletch/tls/ask?domain="+url.QueryEscape(domain), hdr...).code
}

func TestCustomDomainLifecycle(t *testing.T) {
	s := newSite(t)
	b := s.browser()

	if r := b.get("https://custom.shop.test/"); r.code != 200 || !strings.Contains(r.body, "Tenant t-shop.") {
		t.Fatalf("active domain = %d %s", r.code, r.body)
	}
	if code := ask(b, "custom.shop.test", askToken); code != 200 {
		t.Errorf("ask active = %d, want 200", code)
	}
	for _, tok := range []string{"", "wrong-token"} {
		if code := ask(b, "custom.shop.test", tok); code != 403 {
			t.Errorf("ask with token %q = %d, want 403", tok, code)
		}
	}

	for _, host := range []string{"pending.shop.test", "banned.shop.test", "never-added.test"} {
		if r := b.get("https://" + host + "/"); r.code != 404 {
			t.Errorf("%s = %d, want 404", host, r.code)
		}
		if code := ask(b, host, askToken); code != 404 {
			t.Errorf("ask %s = %d, want 404", host, code)
		}
	}

	for _, host := range []string{"brand-a.test", "admin.platform.test", "acme.platform.test"} {
		if code := ask(b, host, askToken); code != 200 {
			t.Errorf("ask platform host %s = %d, want 200", host, code)
		}
	}
	if code := ask(b, "nobody.platform.test", askToken); code != 404 {
		t.Errorf("ask unknown tenant subdomain = %d, want 404", code)
	}

	s.setState("pending.shop.test", domains.StateActive)
	if r := b.get("https://pending.shop.test/"); r.code != 200 {
		t.Errorf("pending domain once active = %d", r.code)
	}
	if code := ask(b, "pending.shop.test", askToken); code != 200 {
		t.Errorf("ask pending domain once active = %d", code)
	}

	s.setState("custom.shop.test", domains.StateSuspended)
	if r := b.get("https://custom.shop.test/"); r.code != 404 {
		t.Errorf("suspended domain = %d, want 404", r.code)
	}
	if code := ask(b, "custom.shop.test", askToken); code != 404 {
		t.Errorf("ask suspended = %d, want 404", code)
	}
}

var csrfRE = regexp.MustCompile(`name="_csrf" value="([^"]+)"`)

// tryHandoff signs user in on auth.platform.test for site and returns the
// response of the login POST.
func tryHandoff(t *testing.T, b *browser, user, site, returnTo string) response {
	t.Helper()
	form := b.get("https://auth.platform.test/login?" + url.Values{"site": {site}, "return_to": {returnTo}}.Encode())
	m := csrfRE.FindStringSubmatch(form.body)
	if form.code != 200 || m == nil {
		t.Fatalf("login form = %d %s", form.code, form.body)
	}
	return b.do(http.MethodPost, "https://auth.platform.test/login", url.Values{
		"_csrf": {m[1]}, "user": {user}, "site": {site}, "return_to": {returnTo},
	})
}

// signIn runs the whole handoff and returns the handoff URL it redeemed.
func signIn(t *testing.T, b *browser, user, site, returnTo string) string {
	t.Helper()
	r := tryHandoff(t, b, user, site, returnTo)
	link := r.header.Get("Location")
	if r.code != http.StatusSeeOther || !strings.HasPrefix(link, "https://"+site+"/_fletch/handoff?token=") {
		t.Fatalf("login = %d, Location %q, body %s", r.code, link, r.body)
	}
	got := b.get(link)
	if got.code != http.StatusSeeOther || got.header.Get("Location") != returnTo {
		t.Fatalf("handoff = %d, Location %q, body %s", got.code, got.header.Get("Location"), got.body)
	}
	for _, c := range got.resp.Cookies() {
		if c.Name == "fletch_session" && c.Domain != "" {
			t.Errorf("session cookie has Domain %q; it must be host-only", c.Domain)
		}
	}
	return link
}

func TestHandoffToACustomDomain(t *testing.T) {
	s := newSite(t)
	b := s.browser()
	if r := b.get("https://custom.shop.test/account"); r.code != http.StatusSeeOther ||
		!strings.HasPrefix(r.header.Get("Location"), "https://auth.platform.test/login?") {
		t.Fatalf("signed-out account = %d %q", r.code, r.header.Get("Location"))
	}

	link := signIn(t, b, "bob", "custom.shop.test", "/account")
	r := b.get("https://custom.shop.test/account")
	if r.code != 200 || !strings.Contains(r.body, "Signed in as Bob on custom.shop.test.") {
		t.Fatalf("account after handoff = %d %s", r.code, r.body)
	}

	if r := b.get("https://www.globex-store.test/account"); r.code != http.StatusSeeOther {
		t.Errorf("the session reached another custom domain: %d", r.code)
	}
	if r := b.get("https://auth.platform.test/login"); strings.Contains(r.body, "Signed in") {
		t.Error("the session reached the auth host")
	}

	other := s.browser()
	if r := other.get(link); r.code != 403 {
		t.Errorf("replayed handoff = %d, want 403", r.code)
	}

	fresh := tryHandoff(t, s.browser(), "bob", "custom.shop.test", "/account").header.Get("Location")
	moved := strings.Replace(fresh, "https://custom.shop.test/", "https://www.globex-store.test/", 1)
	if r := s.browser().get(moved); r.code != 403 {
		t.Errorf("handoff redeemed on another custom domain = %d, want 403", r.code)
	}
	moved = strings.Replace(fresh, "https://custom.shop.test/", "https://pending.shop.test/", 1)
	if r := s.browser().get(moved); r.code != 404 {
		t.Errorf("handoff on a pending domain = %d, want 404 from the resolver", r.code)
	}
	if r := s.browser().get(fresh); r.code != http.StatusSeeOther {
		t.Errorf("wrong-host attempts burned the token: %d", r.code)
	}
}

func TestHandoffRefusals(t *testing.T) {
	s := newSite(t)
	cases := []struct {
		name, user, site, ret string
		want                  int
	}{
		{"other tenant's domain", "bob", "www.globex-store.test", "/account", 403},
		{"pending domain", "bob", "pending.shop.test", "/account", 403},
		{"suspended domain", "bob", "banned.shop.test", "/account", 403},
		{"unknown domain", "bob", "evil.test", "/account", 403},
		{"open redirect", "bob", "custom.shop.test", "https://evil.test/", 400},
		{"scheme-relative redirect", "bob", "custom.shop.test", "//evil.test/", 400},
		{"backslash redirect", "bob", "custom.shop.test", "/\\evil.test", 400},
		{"unknown user", "mallory", "custom.shop.test", "/account", 401},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if r := tryHandoff(t, s.browser(), c.user, c.site, c.ret); r.code != c.want {
				t.Errorf("= %d %q, want %d", r.code, r.header.Get("Location"), c.want)
			}
		})
	}

	b := s.browser()
	link := tryHandoff(t, b, "bob", "custom.shop.test", "/account").header.Get("Location")
	s.setState("custom.shop.test", domains.StateSuspended)
	if r := b.get(link); r.code != 404 {
		t.Errorf("handoff after the domain was suspended = %d, want 404", r.code)
	}
}

// A token for one tenant redeemed on another tenant's domain is refused
// when the session starts, even if something issued it past the login
// checks.
func TestHandoffRedeemChecksTheDomainTenant(t *testing.T) {
	s := newSite(t)
	link, err := s.p.Handoff.Issue(context.Background(), handoff.IssueRequest{
		Subject: "bob", TenantID: "t-shop", TargetHost: "www.globex-store.test", ReturnTo: "/account",
		Data: map[string]string{"name": "Bob", "tenant": "t-shop"},
	})
	if err != nil {
		t.Fatal(err)
	}
	b := s.browser()
	if r := b.get(link); r.code != 403 {
		t.Fatalf("cross-tenant handoff = %d, want 403", r.code)
	}
	if r := b.get("https://www.globex-store.test/account"); r.code != http.StatusSeeOther {
		t.Errorf("cross-tenant handoff left a session: %d", r.code)
	}
}
