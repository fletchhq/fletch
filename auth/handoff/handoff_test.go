package handoff

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

var secret = []byte("0123456789abcdef0123456789abcdef")

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newManager(t *testing.T, opts ...Option) (*Manager, *clock) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)}
	store := &MemoryStore{now: clk.now}
	m, err := New(secret, store, append([]Option{WithClock(clk.now)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return m, clk
}

func issue(t *testing.T, m *Manager, req IssueRequest) string {
	t.Helper()
	to, err := m.Issue(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return to
}

// redeemAt redeems the token of link on host.
func redeemAt(m *Manager, link, host string) (Claims, error) {
	u, err := url.Parse(link)
	if err != nil {
		return Claims{}, err
	}
	r := httptest.NewRequest(http.MethodGet, u.RequestURI(), nil)
	r.Host = host
	return m.Redeem(context.Background(), r)
}

func TestIssueAndRedeem(t *testing.T) {
	m, _ := newManager(t)
	link := issue(t, m, IssueRequest{
		Subject: "user-7", TenantID: "t1", TargetHost: "Custom.Shop.test:8443",
		ReturnTo: "/account?tab=orders", Data: map[string]string{"name": "Ann"},
	})
	u, _ := url.Parse(link)
	if u.Scheme != "https" || u.Host != "custom.shop.test:8443" || u.Path != DefaultPath {
		t.Fatalf("link = %s", link)
	}
	c, err := redeemAt(m, link, "CUSTOM.shop.test.:8443")
	if err != nil {
		t.Fatal(err)
	}
	if c.Subject != "user-7" || c.TenantID != "t1" || c.Host != "custom.shop.test" ||
		c.ReturnTo != "/account?tab=orders" || c.Data["name"] != "Ann" {
		t.Errorf("claims = %+v", c)
	}
	if got := c.ExpiresAt.Sub(c.IssuedAt); got != DefaultTTL {
		t.Errorf("TTL = %v, want %v", got, DefaultTTL)
	}
}

func TestRedeemRejectsTampering(t *testing.T) {
	m, _ := newManager(t)
	link := issue(t, m, IssueRequest{Subject: "user-7", TargetHost: "shop.test"})
	u, _ := url.Parse(link)
	token := u.Query().Get(QueryParam)
	body, sig, _ := strings.Cut(token, ".")

	raw, _ := base64.RawURLEncoding.DecodeString(body)
	var p payload
	_ = json.Unmarshal(raw, &p)
	p.Sub = "admin"
	forged, _ := json.Marshal(p)
	forgedBody := base64.RawURLEncoding.EncodeToString(forged)

	other, _ := New([]byte("another-secret-another-secret-123"), NewMemoryStore())
	otherSig := base64.RawURLEncoding.EncodeToString(other.mac(body))

	flip := []byte(sig)
	if flip[0] == 'A' {
		flip[0] = 'B'
	} else {
		flip[0] = 'A'
	}

	for name, tok := range map[string]string{
		"payload changed":   forgedBody + "." + sig,
		"signature flipped": body + "." + string(flip),
		"other secret":      body + "." + otherSig,
		"no signature":      body,
		"empty signature":   body + ".",
		"empty":             "",
		"garbage":           "!!!.???",
		"too long":          strings.Repeat("a", maxTokenLen+1),
	} {
		t.Run(name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/?"+QueryParam+"="+url.QueryEscape(tok), nil)
			r.Host = "shop.test"
			if _, err := m.Redeem(context.Background(), r); !errors.Is(err, ErrInvalidToken) {
				t.Errorf("err = %v, want ErrInvalidToken", err)
			}
		})
	}
	if _, err := redeemAt(m, link, "shop.test"); err != nil {
		t.Errorf("the genuine token no longer redeems after failed attempts: %v", err)
	}
}

func TestRedeemRejectsExpired(t *testing.T) {
	m, clk := newManager(t, WithTTL(30*time.Second))
	link := issue(t, m, IssueRequest{Subject: "u", TargetHost: "shop.test"})
	clk.advance(30 * time.Second)
	if _, err := redeemAt(m, link, "shop.test"); !errors.Is(err, ErrExpired) {
		t.Fatalf("err = %v, want ErrExpired", err)
	}
	m2, clk2 := newManager(t, WithTTL(30*time.Second))
	link = issue(t, m2, IssueRequest{Subject: "u", TargetHost: "shop.test"})
	clk2.advance(29 * time.Second)
	if _, err := redeemAt(m2, link, "shop.test"); err != nil {
		t.Fatalf("a token one second before expiry: %v", err)
	}
}

func TestRedeemRejectsReplay(t *testing.T) {
	m, _ := newManager(t)
	link := issue(t, m, IssueRequest{Subject: "u", TargetHost: "shop.test"})
	if _, err := redeemAt(m, link, "shop.test"); err != nil {
		t.Fatal(err)
	}
	if _, err := redeemAt(m, link, "shop.test"); !errors.Is(err, ErrReplayed) {
		t.Fatalf("second redeem: err = %v, want ErrReplayed", err)
	}
}

func TestRedeemConcurrentReplayExactlyOneWins(t *testing.T) {
	m, _ := newManager(t)
	link := issue(t, m, IssueRequest{Subject: "u", TargetHost: "shop.test"})
	const n = 20
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = redeemAt(m, link, "shop.test")
		}()
	}
	close(start)
	wg.Wait()
	ok, replayed := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, ErrReplayed):
			replayed++
		default:
			t.Errorf("unexpected error %v", err)
		}
	}
	if ok != 1 || replayed != n-1 {
		t.Fatalf("%d succeeded and %d were replays, want 1 and %d", ok, replayed, n-1)
	}
}

func TestRedeemRejectsOtherHostWithoutConsuming(t *testing.T) {
	m, _ := newManager(t)
	link := issue(t, m, IssueRequest{Subject: "u", TargetHost: "shop-a.com"})
	for _, host := range []string{"shop-b.com", "evil.shop-a.com", "shop-a.com.evil.test", "", "shop a.com", "[::1]"} {
		if _, err := redeemAt(m, link, host); !errors.Is(err, ErrHostMismatch) {
			t.Errorf("host %q: err = %v, want ErrHostMismatch", host, err)
		}
	}
	if _, err := redeemAt(m, link, "shop-a.com"); err != nil {
		t.Fatalf("redeem on the right host after wrong-host attempts: %v", err)
	}
}

var unsafeReturns = []string{
	"https://evil.com",
	"//evil.com",
	"/\\evil.com",
	"\\\\evil.com",
	"javascript:alert(1)",
	"evil.com",
	"/ok\r\nLocation: https://evil.com",
	"/\tevil",
	"/path\\..\\x",
	"/" + strings.Repeat("a", maxReturnToLen),
}

func TestIssueRejectsUnsafeReturnTo(t *testing.T) {
	m, _ := newManager(t)
	for _, ret := range unsafeReturns {
		if _, err := m.Issue(context.Background(), IssueRequest{Subject: "u", TargetHost: "shop.test", ReturnTo: ret}); !errors.Is(err, ErrUnsafeRedirect) {
			t.Errorf("ReturnTo %q: err = %v, want ErrUnsafeRedirect", ret, err)
		}
	}
	for _, ret := range []string{"/", "/account", "/a/b?c=d&e=%2F%2Fx#frag", "/search?q=https://x"} {
		if !SafeReturnTo(ret) {
			t.Errorf("SafeReturnTo(%q) = false, want true", ret)
		}
	}
}

// A token signed with the real secret but carrying an unsafe return path,
// as if Issue had a bug, still does not redirect off the host.
func TestRedeemRejectsUnsafeReturnToInASignedToken(t *testing.T) {
	m, clk := newManager(t)
	for _, ret := range unsafeReturns {
		if len(ret) > maxReturnToLen {
			continue // the token itself would exceed maxTokenLen
		}
		p := payload{V: 1, Sub: "u", Hst: "shop.test", Ret: ret, Non: "n-" + ret, Iat: clk.now().Unix(), Exp: clk.now().Add(time.Minute).Unix()}
		b, _ := json.Marshal(p)
		body := base64.RawURLEncoding.EncodeToString(b)
		tok := body + "." + base64.RawURLEncoding.EncodeToString(m.mac(body))
		if _, err := redeemAt(m, "https://shop.test/?"+QueryParam+"="+tok, "shop.test"); !errors.Is(err, ErrUnsafeRedirect) {
			t.Errorf("ReturnTo %q: err = %v, want ErrUnsafeRedirect", ret, err)
		}
	}
}

func TestAllowHost(t *testing.T) {
	var mu sync.Mutex
	allowed := map[string]bool{"shop.test": true}
	m, _ := newManager(t, WithAllowHost(func(_ context.Context, host string) bool {
		mu.Lock()
		defer mu.Unlock()
		return allowed[host]
	}))
	if _, err := m.Issue(context.Background(), IssueRequest{Subject: "u", TargetHost: "other.test"}); !errors.Is(err, ErrHostNotAllowed) {
		t.Errorf("Issue to a disallowed host: err = %v, want ErrHostNotAllowed", err)
	}
	link := issue(t, m, IssueRequest{Subject: "u", TargetHost: "shop.test"})
	mu.Lock()
	allowed["shop.test"] = false
	mu.Unlock()
	if _, err := redeemAt(m, link, "shop.test"); !errors.Is(err, ErrHostNotAllowed) {
		t.Fatalf("Redeem after the host was suspended: err = %v, want ErrHostNotAllowed", err)
	}
	mu.Lock()
	allowed["shop.test"] = true
	mu.Unlock()
	if _, err := redeemAt(m, link, "shop.test"); err != nil {
		t.Fatalf("a rejected redeem consumed the token: %v", err)
	}
}

func TestIssueRejectsBadRequests(t *testing.T) {
	m, _ := newManager(t)
	for _, host := range []string{"", "bad host", "a..b", "-a.test", "evil.com/x", "a.test:port", "123", "[::1"} {
		if _, err := m.Issue(context.Background(), IssueRequest{Subject: "u", TargetHost: host}); !errors.Is(err, ErrHostNotAllowed) {
			t.Errorf("TargetHost %q: err = %v, want ErrHostNotAllowed", host, err)
		}
	}
	if _, err := m.Issue(context.Background(), IssueRequest{TargetHost: "shop.test"}); err == nil {
		t.Error("Issue accepted an empty Subject")
	}
}

func TestNewValidates(t *testing.T) {
	store := NewMemoryStore()
	for name, fn := range map[string]func() (*Manager, error){
		"short secret": func() (*Manager, error) { return New(secret[:31], store) },
		"nil store":    func() (*Manager, error) { return New(secret, nil) },
		"zero TTL":     func() (*Manager, error) { return New(secret, store, WithTTL(0)) },
		"long TTL":     func() (*Manager, error) { return New(secret, store, WithTTL(MaxTTL+time.Second)) },
		"bad path":     func() (*Manager, error) { return New(secret, store, WithPath("//evil")) },
		"bad scheme":   func() (*Manager, error) { return New(secret, store, WithScheme("javascript")) },
	} {
		if _, err := fn(); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
}

type failingStore struct{}

func (failingStore) Consume(context.Context, string, time.Duration) (bool, error) {
	return false, errors.New("store down")
}

func TestHandler(t *testing.T) {
	m, _ := newManager(t, WithScheme("http"))
	var got Claims
	h := m.Handler(func(w http.ResponseWriter, _ *http.Request, c Claims) error {
		got = c
		http.SetCookie(w, &http.Cookie{Name: "sid", Value: c.Subject})
		return nil
	})
	link := issue(t, m, IssueRequest{Subject: "u", TargetHost: "shop.test", ReturnTo: "/account"})
	u, _ := url.Parse(link)
	serve := func(method, host string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, u.RequestURI(), nil)
		r.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		return rec
	}
	if rec := serve(http.MethodPost, "shop.test"); rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", rec.Code)
	}
	if rec := serve(http.MethodGet, "other.test"); rec.Code != http.StatusForbidden {
		t.Errorf("wrong host = %d, want 403", rec.Code)
	}
	rec := serve(http.MethodGet, "shop.test")
	if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/account" || got.Subject != "u" {
		t.Fatalf("redeem = %d %q, claims %+v", rec.Code, rec.Header().Get("Location"), got)
	}
	if rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Errorf("headers = %v", rec.Header())
	}
	if rec := serve(http.MethodGet, "shop.test"); rec.Code != http.StatusForbidden {
		t.Errorf("replay = %d, want 403", rec.Code)
	}

	for _, c := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("tenant: %w", ErrHostNotAllowed), http.StatusForbidden},
		{errors.New("session store down"), http.StatusInternalServerError},
	} {
		link := issue(t, m, IssueRequest{Subject: "u", TargetHost: "shop.test"})
		u, _ := url.Parse(link)
		r := httptest.NewRequest(http.MethodGet, u.RequestURI(), nil)
		r.Host = "shop.test"
		rec := httptest.NewRecorder()
		m.Handler(func(http.ResponseWriter, *http.Request, Claims) error { return c.err }).ServeHTTP(rec, r)
		if rec.Code != c.want {
			t.Errorf("login error %v = %d, want %d", c.err, rec.Code, c.want)
		}
	}

	down, err := New(secret, failingStore{})
	if err != nil {
		t.Fatal(err)
	}
	link = issue(t, down, IssueRequest{Subject: "u", TargetHost: "shop.test"})
	u, _ = url.Parse(link)
	r := httptest.NewRequest(http.MethodGet, u.RequestURI(), nil)
	r.Host = "shop.test"
	rec = httptest.NewRecorder()
	down.Handler(func(http.ResponseWriter, *http.Request, Claims) error { return nil }).ServeHTTP(rec, r)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("store failure = %d, want 503", rec.Code)
	}
}

func TestMemoryStorePrunesExpiredNonces(t *testing.T) {
	clk := &clock{t: time.Unix(0, 0)}
	s := &MemoryStore{now: clk.now}
	ctx := context.Background()
	for i := range 5000 {
		if ok, _ := s.Consume(ctx, "n"+string(rune('a'+i%26))+time.Duration(i).String(), time.Second); !ok {
			t.Fatalf("fresh nonce %d reported as used", i)
		}
		clk.advance(10 * time.Millisecond)
	}
	if n := s.Len(); n > 2*minPruneAt {
		t.Errorf("store holds %d nonces with ~100 live; pruning is not bounding it", n)
	}
	if ok, _ := s.Consume(ctx, "x", time.Second); !ok {
		t.Fatal("fresh nonce rejected")
	}
	if ok, _ := s.Consume(ctx, "x", time.Second); ok {
		t.Fatal("nonce consumed twice within its TTL")
	}
	clk.advance(time.Second)
	if ok, _ := s.Consume(ctx, "x", time.Second); !ok {
		t.Fatal("nonce still blocked after its TTL")
	}
}
