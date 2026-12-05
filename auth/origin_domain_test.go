package auth_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/auth"
)

func TestOriginProtectionFunc(t *testing.T) {
	var asked []string
	mw, err := auth.OriginProtectionFunc(func(r *http.Request, origin string) bool {
		asked = append(asked, origin)
		return origin == "https://custom.brand.com"
	}, "https://trusted.example.com")
	if err != nil {
		t.Fatal(err)
	}
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	do := func(origin, site string) int {
		r := httptest.NewRequest("POST", "https://app.example.com/x", strings.NewReader(""))
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, tc := range []struct {
		name, origin, site string
		want               int
		asks               bool
	}{
		{"same origin", "https://app.example.com", "same-origin", 204, false},
		{"static trusted", "https://trusted.example.com", "cross-site", 204, false},
		{"dynamic trust allows", "https://custom.brand.com", "cross-site", 204, true},
		{"dynamic trust denies", "https://evil.example.com", "cross-site", 403, true},
		{"cross-site without Origin", "", "cross-site", 403, false},
	} {
		asked = nil
		if c := do(tc.origin, tc.site); c != tc.want {
			t.Errorf("%s: code = %d, want %d", tc.name, c, tc.want)
		}
		if got := len(asked) > 0; got != tc.asks {
			t.Errorf("%s: trust asked = %v (%q), want %v", tc.name, got, asked, tc.asks)
		}
	}

	mw, err = auth.OriginProtectionFunc(nil)
	if err != nil {
		t.Fatal(err)
	}
	h = mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	if c := do("https://evil.example.com", "cross-site"); c != 403 {
		t.Errorf("nil trust, cross-site POST = %d", c)
	}
	if _, err := auth.OriginProtectionFunc(nil, "not a url"); err == nil {
		t.Error("bad trusted origin accepted")
	}
}

// sessionCookieDomains logs in and out on host and returns the Domain of the
// session cookie each one sets.
func sessionCookieDomains(t *testing.T, host string, opts ...auth.CookieOption) (login, logout string) {
	t.Helper()
	c, err := auth.NewSessionCookie(auth.MemorySessions(), secret, opts...)
	if err != nil {
		t.Fatal(err)
	}
	set := func(w *httptest.ResponseRecorder) *http.Cookie {
		t.Helper()
		cks := w.Result().Cookies()
		if len(cks) != 1 || cks[0].Name != "fletch_session" {
			t.Fatalf("cookies on %s: %v", host, cks)
		}
		return cks[0]
	}
	w := httptest.NewRecorder()
	if err := c.Login(w, httptest.NewRequest("POST", "https://"+host+"/login", nil), "u1", nil); err != nil {
		t.Fatal(err)
	}
	in := set(w)
	r := httptest.NewRequest("POST", "https://"+host+"/logout", nil)
	r.AddCookie(&http.Cookie{Name: in.Name, Value: in.Value})
	w = httptest.NewRecorder()
	if err := c.Logout(w, r); err != nil {
		t.Fatal(err)
	}
	out := set(w)
	if out.MaxAge >= 0 {
		t.Fatalf("logout on %s does not expire the cookie: MaxAge %d", host, out.MaxAge)
	}
	return in.Domain, out.Domain
}

func TestCookieDomain(t *testing.T) {
	byHost := auth.WithCookieDomainFunc(func(r *http.Request) string {
		if strings.HasSuffix(r.Host, ".platform.com") {
			return ".platform.com"
		}
		return ""
	})
	for _, tc := range []struct {
		name, host string
		opts       []auth.CookieOption
		want       string
	}{
		{"default is host-only", "app.platform.com", nil, ""},
		{"static domain", "app.platform.com", []auth.CookieOption{auth.WithCookieDomain(".platform.com")}, "platform.com"},
		{"func on platform subdomain", "app.platform.com", []auth.CookieOption{byHost}, "platform.com"},
		{"func on custom domain", "custom.brand.com", []auth.CookieOption{byHost}, ""},
	} {
		in, out := sessionCookieDomains(t, tc.host, tc.opts...)
		if in != tc.want || out != tc.want {
			t.Errorf("%s: login Domain %q, logout Domain %q, want %q", tc.name, in, out, tc.want)
		}
	}
}
