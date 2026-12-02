package signedurl_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/signedurl"
)

var secret = []byte("0123456789abcdef0123456789abcdef")

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func setup(t *testing.T) (*signedurl.Signer, *clock) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s, err := signedurl.New(secret, signedurl.WithClock(clk.now))
	if err != nil {
		t.Fatal(err)
	}
	return s, clk
}

func TestSignVerify(t *testing.T) {
	s, clk := setup(t)
	link, err := s.Sign("https://example.com/verify/a%20b?user=7&token=x&user=8", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(link, "https://example.com/verify/a%20b?") {
		t.Fatalf("link = %s", link)
	}
	if err := s.VerifyURL(link); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", strings.TrimPrefix(link, "https://example.com"), nil)
	if err := s.Verify(r); err != nil {
		t.Fatal(err)
	}
	clk.t = clk.t.Add(time.Hour - time.Second)
	if err := s.VerifyURL(link); err != nil {
		t.Fatalf("expired early: %v", err)
	}
	clk.t = clk.t.Add(time.Second)
	if err := s.VerifyURL(link); !errors.Is(err, signedurl.ErrExpired) {
		t.Fatalf("err = %v", err)
	}
}

func TestQueryOrderDoesNotMatter(t *testing.T) {
	s, _ := setup(t)
	link, _ := s.Sign("/p?a=1&b=2", time.Hour)
	u, _ := url.Parse(link)
	q := u.Query()
	reordered := "/p?sig=" + url.QueryEscape(q.Get("sig")) + "&b=2&expires=" + q.Get("expires") + "&a=1"
	if err := s.VerifyURL(reordered); err != nil {
		t.Fatal(err)
	}
}

func TestTamperingAndMissing(t *testing.T) {
	s, _ := setup(t)
	link, _ := s.Sign("/pay?amount=10&to=ann", time.Hour)
	u, _ := url.Parse(link)

	mut := func(f func(q url.Values, u *url.URL)) string {
		c := *u
		q := c.Query()
		f(q, &c)
		c.RawQuery = q.Encode()
		return c.String()
	}
	for name, bad := range map[string]string{
		"changed param": mut(func(q url.Values, _ *url.URL) { q.Set("amount", "1000") }),
		"added param":   mut(func(q url.Values, _ *url.URL) { q.Set("admin", "1") }),
		"removed param": mut(func(q url.Values, _ *url.URL) { q.Del("to") }),
		"changed path":  mut(func(_ url.Values, c *url.URL) { c.Path = "/refund" }),
		"longer expiry": mut(func(q url.Values, _ *url.URL) { q.Set("expires", "9999999999") }),
		"bad expiry":    mut(func(q url.Values, _ *url.URL) { q.Set("expires", "soon") }),
		"bad sig":       mut(func(q url.Values, _ *url.URL) { q.Set("sig", "AAAA") }),
	} {
		if err := s.VerifyURL(bad); !errors.Is(err, signedurl.ErrInvalidSignature) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	for name, bad := range map[string]string{
		"unsigned":   "/pay?amount=10",
		"no sig":     mut(func(q url.Values, _ *url.URL) { q.Del("sig") }),
		"no expires": mut(func(q url.Values, _ *url.URL) { q.Del("expires") }),
	} {
		if err := s.VerifyURL(bad); !errors.Is(err, signedurl.ErrMissingSignature) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	other, _ := signedurl.New([]byte("ffffffffffffffffffffffffffffffff"))
	if err := other.VerifyURL(link); !errors.Is(err, signedurl.ErrInvalidSignature) {
		t.Errorf("other secret: %v", err)
	}
}

func TestSignAtAndValidation(t *testing.T) {
	s, clk := setup(t)
	link, err := s.SignAt("/x", clk.t.Add(time.Minute))
	if err != nil || s.VerifyURL(link) != nil {
		t.Fatalf("%v", err)
	}
	if _, err := s.Sign("/x", 0); err == nil {
		t.Fatal("zero ttl accepted")
	}
	if _, err := signedurl.New([]byte("short")); err == nil {
		t.Fatal("short secret accepted")
	}
	re, _ := s.Sign(link, time.Hour)
	if strings.Count(re, "sig=") != 1 || s.VerifyURL(re) != nil {
		t.Fatalf("re-sign = %s", re)
	}
}

func TestRequireSignature(t *testing.T) {
	s, clk := setup(t)
	h := s.RequireSignature()(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	link, _ := s.Sign("/go?u=1", time.Minute)

	get := func(target string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		return rec.Code
	}
	if got := get(link); got != 204 {
		t.Fatalf("valid: %d", got)
	}
	if got := get("/go?u=1"); got != 401 {
		t.Fatalf("missing: %d", got)
	}
	if got := get(strings.Replace(link, "u=1", "u=2", 1)); got != 403 {
		t.Fatalf("tampered: %d", got)
	}
	clk.t = clk.t.Add(time.Minute)
	if got := get(link); got != 403 {
		t.Fatalf("expired: %d", got)
	}

	var why error
	custom := s.RequireSignature(func(w http.ResponseWriter, r *http.Request, err error) {
		why = err
		w.WriteHeader(http.StatusGone)
	})(http.NotFoundHandler())
	rec := httptest.NewRecorder()
	custom.ServeHTTP(rec, httptest.NewRequest("GET", link, nil))
	if rec.Code != http.StatusGone || !errors.Is(why, signedurl.ErrExpired) {
		t.Fatalf("custom: %d %v", rec.Code, why)
	}
}

func TestRepeatedValueOrderIsSigned(t *testing.T) {
	s, _ := setup(t)
	link, _ := s.Sign("/grant?role=viewer&role=admin", time.Hour)
	if err := s.VerifyURL(link); err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(link)
	q := u.Query()
	q["role"] = []string{"admin", "viewer"}
	u.RawQuery = q.Encode()
	if err := s.VerifyURL(u.String()); !errors.Is(err, signedurl.ErrInvalidSignature) {
		t.Fatalf("reordered repeated values: err = %v", err)
	}
}

func TestDuplicateSignatureParams(t *testing.T) {
	s, _ := setup(t)
	link, _ := s.Sign("/p?a=1", time.Hour)
	u, _ := url.Parse(link)
	q := u.Query()
	for name, raw := range map[string]string{
		"two sigs":     link + "&sig=" + url.QueryEscape(q.Get("sig")),
		"two expires":  link + "&expires=" + q.Get("expires"),
		"other sig":    link + "&sig=AAAA",
		"later expiry": link + "&expires=9999999999",
	} {
		if err := s.VerifyURL(raw); !errors.Is(err, signedurl.ErrInvalidSignature) {
			t.Errorf("%s: err = %v", name, err)
		}
		r := httptest.NewRequest("GET", raw, nil)
		if err := s.Verify(r); !errors.Is(err, signedurl.ErrInvalidSignature) {
			t.Errorf("%s (request): err = %v", name, err)
		}
	}
}

func TestMalformedQuery(t *testing.T) {
	s, _ := setup(t)
	link, _ := s.Sign("/p?a=1", time.Hour)
	for name, raw := range map[string]string{
		"bad escape":  link + "&b=%zz",
		"semicolon":   link + "&b=1;c=2",
		"bad key esc": link + "&%zz=1",
	} {
		if err := s.VerifyURL(raw); !errors.Is(err, signedurl.ErrInvalidSignature) {
			t.Errorf("%s: err = %v", name, err)
		}
		r := httptest.NewRequest("GET", "/", nil)
		r.URL, _ = url.Parse(raw)
		if err := s.Verify(r); !errors.Is(err, signedurl.ErrInvalidSignature) {
			t.Errorf("%s (request): err = %v", name, err)
		}
	}
	if _, err := s.Sign("/p?a=%zz", time.Hour); err == nil {
		t.Error("signed a malformed query")
	}
}
