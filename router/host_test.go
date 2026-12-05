package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNormalizeHost(t *testing.T) {
	long63 := strings.Repeat("a", 63)
	tests := []struct {
		in   string
		want string
		ok   bool
	}{
		{"example.com", "example.com", true},
		{"Example.COM", "example.com", true},
		{"example.com:8080", "example.com", true},
		{"example.com:", "example.com", true},
		{"example.com.", "example.com", true},
		{"example.com.:443", "example.com", true},
		{"localhost", "localhost", true},
		{"a-b.c", "a-b.c", true},
		{"xn--bcher-kva.example", "xn--bcher-kva.example", true},
		{long63 + ".com", long63 + ".com", true},
		{"127.0.0.1", "127.0.0.1", true},
		{"127.0.0.1:80", "127.0.0.1", true},
		{"[::1]", "[::1]", true},
		{"[::1]:8080", "[::1]", true},
		{"[0:0:0:0:0:0:0:1]", "[::1]", true},
		{"[2001:DB8::1]", "[2001:db8::1]", true},
		{"::1", "[::1]", true},

		{"", "", false},
		{".", "", false},
		{"example.com..", "", false},
		{".example.com", "", false},
		{"a..b", "", false},
		{"-a.com", "", false},
		{"a-.com", "", false},
		{"a_b.com", "", false},
		{"bücher.example", "", false},
		{"a b.com", "", false},
		{"a/b.com", "", false},
		{"*.example.com", "", false},
		{"example.com:http", "", false},
		{"example.com:123456", "", false},
		{"a" + long63 + ".com", "", false},
		{strings.Repeat("a.", 127) + "aa", "", false},
		{"1.2.3", "", false},
		{"256.1.1.1", "", false},
		{"01.1.1.1", "", false},
		{"[::1", "", false},
		{"[::1]x", "", false},
		{"[127.0.0.1]", "", false},
		{"[fe80::1%25en0]", "", false},
		{"[]", "", false},
	}
	for _, tt := range tests {
		got, ok := NormalizeHost(tt.in)
		if got != tt.want || ok != tt.ok {
			t.Errorf("NormalizeHost(%q) = %q, %v; want %q, %v", tt.in, got, ok, tt.want, tt.ok)
		}
	}
	if _, ok := NormalizeHost(strings.Repeat("a.", 126) + "a"); !ok {
		t.Error("253-byte host rejected")
	}
}

func FuzzNormalizeHost(f *testing.F) {
	for _, s := range []string{"example.com", "EXAMPLE.com:80", "[::1]:443", "a..b", "127.0.0.1", "x.", "::1", "-a.b", "\xff"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, in string) {
		got, ok := NormalizeHost(in)
		if !ok {
			if got != "" {
				t.Fatalf("NormalizeHost(%q) = %q with ok false", in, got)
			}
			return
		}
		again, ok2 := NormalizeHost(got)
		if !ok2 || again != got {
			t.Fatalf("NormalizeHost not idempotent: %q -> %q -> %q, %v", in, got, again, ok2)
		}
		if strings.HasPrefix(got, "[") {
			return
		}
		if len(got) == 0 || len(got) > 253 || strings.HasSuffix(got, ".") {
			t.Fatalf("NormalizeHost(%q) = %q: bad length or trailing dot", in, got)
		}
		for _, l := range strings.Split(got, ".") {
			if !validLabel(l) {
				t.Fatalf("NormalizeHost(%q) = %q: bad label %q", in, got, l)
			}
		}
	})
}

// hostEcho writes the matched host pattern, the normalized host, and the
// named parameters.
func hostEcho(label string, params ...string) func(c *Ctx, in *fastIn) (string, error) {
	return func(c *Ctx, _ *fastIn) (string, error) {
		s := label + " pattern=" + c.HostPattern() + " host=" + c.Host()
		for _, p := range params {
			s += " " + p + "=" + c.Param(p)
		}
		return s, nil
	}
}

func doHost(h http.Handler, method, host, target string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func precedenceRouter(opts ...Option) *Router {
	r := New(opts...)
	GetText(r, "", "/", hostEcho("root"))
	GetText(r, "", "/healthz", hostEcho("health"))
	GetText(r.Host("Admin.Platform.com"), "", "/", hostEcho("admin"))
	GetText(r.Host("{site}.platform.com"), "", "/", hostEcho("site", "site"))
	GetText(r.Host("{a}.{b}.platform.com"), "", "/", hostEcho("two", "a", "b"))
	GetText(r.Host("{x}.eu.platform.com"), "", "/", hostEcho("eu", "x"))
	GetText(r.Host("{code:[0-9]+}.shop.com"), "", "/", hostEcho("code", "code"))
	GetText(r.Host("{slug}.shop.com"), "", "/", hostEcho("slug", "slug"))
	GetText(r.Host("{first}.order.com"), "", "/", hostEcho("first", "first"))
	GetText(r.Host("{second:.+}.order.com"), "", "/", hostEcho("second", "second"))
	GetText(r.Host("{third:[a-z]+}.order.com"), "", "/", hostEcho("third", "third"))
	GetText(r.Host("127.0.0.1"), "", "/", hostEcho("loopback"))
	GetText(r.Host("[::1]"), "", "/", hostEcho("v6"))
	GetText(r.Host("*"), "", "/", hostEcho("any"))
	return r
}

func TestHostPrecedence(t *testing.T) {
	r := precedenceRouter()
	tests := []struct {
		host, want string
	}{
		{"admin.platform.com", "admin pattern=admin.platform.com host=admin.platform.com"},
		{"ADMIN.platform.com.:443", "admin pattern=admin.platform.com host=admin.platform.com"},
		{"acme.platform.com", "site pattern={site}.platform.com host=acme.platform.com site=acme"},
		{"Acme.Platform.com", "site pattern={site}.platform.com host=acme.platform.com site=acme"},
		{"a.us.platform.com", "two pattern={a}.{b}.platform.com host=a.us.platform.com a=a b=us"},
		{"a.eu.platform.com", "eu pattern={x}.eu.platform.com host=a.eu.platform.com x=a"},
		{"123.shop.com", "code pattern={code:[0-9]+}.shop.com host=123.shop.com code=123"},
		{"abc.shop.com", "slug pattern={slug}.shop.com host=abc.shop.com slug=abc"},
		{"abc.order.com", "second pattern={second:.+}.order.com host=abc.order.com second=abc"},
		{"a-b.order.com", "second pattern={second:.+}.order.com host=a-b.order.com second=a-b"},
		{"platform.com", "any pattern=* host=platform.com"},
		{"x.y.z.platform.com", "any pattern=* host=x.y.z.platform.com"},
		{"brand.example", "any pattern=* host=brand.example"},
		{"127.0.0.1:8080", "loopback pattern=127.0.0.1 host=127.0.0.1"},
		{"[0::1]:8080", "v6 pattern=[::1] host=[::1]"},
		{"10.0.0.1", "any pattern=* host=10.0.0.1"},
		{"[::2]", "any pattern=* host=[::2]"},
	}
	for _, tt := range tests {
		rec := doHost(r, "GET", tt.host, "/")
		if rec.Code != 200 || rec.Body.String() != tt.want {
			t.Errorf("host %q: %d %q, want %q", tt.host, rec.Code, rec.Body.String(), tt.want)
		}
	}
}

func TestHostParamNeverMatchesIP(t *testing.T) {
	r := New()
	GetText(r.Host("{a}.{b}.{c}.{d}"), "", "/", hostEcho("param"))
	GetText(r.Host("{a}.0.0.1"), "", "/", hostEcho("param"))
	GetText(r, "", "/", hostEcho("root"))
	for _, h := range []string{"127.0.0.1", "10.0.0.1:80", "[::1]"} {
		if got := doHost(r, "GET", h, "/").Body.String(); got != "root pattern= host="+mustNormalize(t, h) {
			t.Errorf("host %q: %q", h, got)
		}
	}
	if got := doHost(r, "GET", "a.b.c.example", "/").Body.String(); !strings.HasPrefix(got, "param") {
		t.Errorf("name host: %q", got)
	}
}

func mustNormalize(t *testing.T, h string) string {
	t.Helper()
	n, ok := NormalizeHost(h)
	if !ok {
		t.Fatalf("NormalizeHost(%q) failed", h)
	}
	return n
}

func TestHostFallthrough(t *testing.T) {
	build := func(opts ...Option) *Router {
		r := New(opts...)
		GetText(r, "", "/healthz", hostEcho("health"))
		r.Mount("/assets", echo("root-assets"))
		g := r.Host("{site}.platform.com")
		GetText(g, "", "/", hostEcho("site", "site"))
		g.Mount("/files", echo("site-files"))
		GetText(r.Host("admin.platform.com"), "", "/", hostEcho("admin"))
		return r
	}
	tests := []struct {
		name       string
		strict     bool
		notFound   bool
		host, path string
		code       int
		body       string
	}{
		{"group route", false, false, "a.platform.com", "/", 200, "site pattern={site}.platform.com host=a.platform.com site=a"},
		{"group mount", false, false, "a.platform.com", "/files/x", 200, "site-files"},
		{"fall to root route", false, false, "a.platform.com", "/healthz", 200, "health pattern= host=a.platform.com"},
		{"fall to root mount", false, false, "a.platform.com", "/assets/app.css", 200, "root-assets"},
		{"unknown host root", false, false, "other.com", "/healthz", 200, "health pattern= host=other.com"},
		{"unknown host miss", false, false, "other.com", "/", 404, "404 page not found\n"},
		{"unknown host custom 404", false, true, "other.com", "/", 421, "no such site"},
		{"known host miss is plain 404", false, true, "a.platform.com", "/nope", 404, "404 page not found\n"},
		{"strict group route", true, false, "a.platform.com", "/", 200, "site pattern={site}.platform.com host=a.platform.com site=a"},
		{"strict no root route", true, false, "a.platform.com", "/healthz", 404, "404 page not found\n"},
		{"strict no root mount", true, false, "admin.platform.com", "/assets/x", 404, "404 page not found\n"},
		{"strict unknown host root", true, false, "other.com", "/healthz", 200, "health pattern= host=other.com"},
		{"strict unknown host custom 404", true, true, "other.com", "/", 421, "no such site"},
		{"missing host root", false, true, "", "/healthz", 200, "health pattern= host="},
		{"missing host custom 404", false, true, "", "/", 421, "no such site"},
		{"invalid host", false, false, "bad_host.com", "/healthz", 400, "invalid Host\n"},
		{"invalid host strict", true, true, "-x.com", "/", 400, "invalid Host\n"},
	}
	for _, tt := range tests {
		var opts []Option
		if tt.strict {
			opts = append(opts, WithHostFallthrough(false))
		}
		if tt.notFound {
			opts = append(opts, WithNotFoundHost(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(421)
				fmt.Fprint(w, "no such site")
			})))
		}
		rec := doHost(build(opts...), "GET", tt.host, tt.path)
		if rec.Code != tt.code || rec.Body.String() != tt.body {
			t.Errorf("%s: %d %q, want %d %q", tt.name, rec.Code, rec.Body.String(), tt.code, tt.body)
		}
	}
}

func TestHostMethodNotAllowed(t *testing.T) {
	build := func(opts ...Option) *Router {
		r := New(opts...)
		r.Handle("DELETE", "/items", echo("root"))
		r.Handle("GET", "/only-root", echo("root"))
		g := r.Host("{site}.platform.com")
		g.Handle("POST", "/items", echo("site"))
		g.Handle("PUT", "/items", echo("site"))
		r.Host("admin.platform.com").Handle("PATCH", "/items", echo("admin"))
		return r
	}
	tests := []struct {
		strict     bool
		host, path string
		code       int
		allow      string
	}{
		{false, "a.platform.com", "/items", 405, "DELETE, POST, PUT"},
		{true, "a.platform.com", "/items", 405, "POST, PUT"},
		{false, "admin.platform.com", "/items", 405, "DELETE, PATCH"},
		{false, "other.com", "/items", 405, "DELETE"},
		{true, "other.com", "/items", 405, "DELETE"},
		{false, "a.platform.com", "/only-root", 405, "GET"},
		{true, "a.platform.com", "/only-root", 404, ""},
	}
	for _, tt := range tests {
		var opts []Option
		if tt.strict {
			opts = append(opts, WithHostFallthrough(false))
		}
		rec := doHost(build(opts...), "OPTIONS", tt.host, tt.path)
		if rec.Code != tt.code || rec.Header().Get("Allow") != tt.allow {
			t.Errorf("strict=%v %s%s: %d Allow=%q, want %d %q", tt.strict, tt.host, tt.path, rec.Code, rec.Header().Get("Allow"), tt.code, tt.allow)
		}
	}
}

func TestHostParamsReachHandlers(t *testing.T) {
	r := New()
	g := r.Host("{site:[a-z]+}.platform.com", func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("X-Site", req.PathValue("site"))
			next.ServeHTTP(w, req)
		})
	})
	g.Handle("GET", "/u/{id}", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, req.PathValue("site")+"/"+req.PathValue("id"))
	}))
	GetText(g.Group("/t"), "", "/{id}", hostEcho("typed", "site", "id"))
	g.Mount("/mnt", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprint(w, "mnt "+req.PathValue("site")+" "+req.URL.Path)
	}))
	rec := doHost(r, "GET", "acme.platform.com", "/u/7")
	if rec.Body.String() != "acme/7" || rec.Header().Get("X-Site") != "acme" {
		t.Fatalf("std route: %q X-Site=%q", rec.Body.String(), rec.Header().Get("X-Site"))
	}
	rec = doHost(r, "GET", "acme.platform.com", "/t/9")
	if got := rec.Body.String(); got != "typed pattern={site:[a-z]+}.platform.com host=acme.platform.com site=acme id=9" {
		t.Fatalf("typed route: %q", got)
	}
	if got := rec.Header().Get("X-Site"); got != "acme" {
		t.Fatalf("typed route middleware X-Site=%q", got)
	}
	rec = doHost(r, "GET", "acme.platform.com", "/mnt/x")
	if rec.Body.String() != "mnt acme /mnt/x" || rec.Header().Get("X-Site") != "acme" {
		t.Fatalf("mount: %q X-Site=%q", rec.Body.String(), rec.Header().Get("X-Site"))
	}
	if got := doHost(r, "GET", "acme1.platform.com", "/u/7").Code; got != 404 {
		t.Fatalf("constraint miss: %d", got)
	}
}

func TestHostBlindCtxHostEmpty(t *testing.T) {
	r := New()
	GetText(r, "", "/", hostEcho("root"))
	if got := doHost(r, "GET", "Example.com", "/").Body.String(); got != "root pattern= host=" {
		t.Fatalf("got %q", got)
	}
}

func TestHostRegistrationPanics(t *testing.T) {
	tests := []struct {
		name string
		fn   func(r *Router)
	}{
		{"empty", func(r *Router) { r.Host("") }},
		{"multi-label wildcard", func(r *Router) { r.Host("*.foo.com") }},
		{"inner wildcard", func(r *Router) { r.Host("a.*.com") }},
		{"empty param", func(r *Router) { r.Host("{}.foo.com") }},
		{"bad regexp", func(r *Router) { r.Host("{a:[}.foo.com") }},
		{"partial label", func(r *Router) { r.Host("{a}-x.foo.com") }},
		{"catch-all", func(r *Router) { r.Host("{a...}.foo.com") }},
		{"unclosed", func(r *Router) { r.Host("{a.foo.com") }},
		{"empty label", func(r *Router) { r.Host("{a}..foo.com") }},
		{"invalid char", func(r *Router) { r.Host("a_b.com") }},
		{"invalid static label", func(r *Router) { r.Host("{a}.-b.com") }},
		{"port", func(r *Router) { r.Host("foo.com:8080") }},
		{"trailing colon", func(r *Router) { r.Host("foo.com:") }},
		{"duplicate host param", func(r *Router) { r.Host("{a}.{a}.com") }},
		{"nested Host", func(r *Router) { r.Host("a.com").Host("b.com") }},
		{"nested Host via Group", func(r *Router) { r.Host("a.com").Group("/x").Host("b.com") }},
		{"host/path name collision", func(r *Router) { r.Host("{id}.foo.com").Handle("GET", "/u/{id}", echo("")) }},
		{"ambiguous", func(r *Router) {
			r.Host("{a}.foo.com")
			r.Host("{b}.foo.com")
		}},
		{"ambiguous constrained", func(r *Router) {
			r.Host("{a:[0-9]+}.foo.com")
			r.Host("{b:[0-9]+}.foo.com")
		}},
		{"too many params", func(r *Router) {
			r.Host("{a}.{b}.{c}.{d}.{e}.com").Handle("GET", "/{f}/{g}/{h}/{i}", echo(""))
		}},
		{"after first request", func(r *Router) {
			doHost(r, "GET", "x.com", "/")
			r.Host("x.com")
		}},
	}
	for _, tt := range tests {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", tt.name)
				}
			}()
			tt.fn(New())
		}()
	}
}

func TestHostGroupsShareByPattern(t *testing.T) {
	r := New()
	r.Host("A.com").Handle("GET", "/a", echo("a"))
	r.Host("a.com").Handle("GET", "/b", echo("b"))
	r.Host("{s}.x.com").Handle("GET", "/a", echo("xa"))
	r.Host("{s}.x.com").Handle("GET", "/b", echo("xb"))
	r.Host("{s:[a-z]+}.x.com").Handle("GET", "/a", echo("constrained"))
	r.Host("*").Handle("GET", "/a", echo("any"))
	r.Host("*").Handle("GET", "/b", echo("any-b"))
	for _, tt := range []struct{ host, path, want string }{
		{"a.com", "/a", "a"}, {"a.com", "/b", "b"},
		{"1.x.com", "/a", "xa"}, {"1.x.com", "/b", "xb"}, {"q.x.com", "/a", "constrained"},
		{"z.com", "/a", "any"}, {"z.com", "/b", "any-b"},
	} {
		if got := doHost(r, "GET", tt.host, tt.path).Body.String(); got != tt.want {
			t.Errorf("%s%s = %q, want %q", tt.host, tt.path, got, tt.want)
		}
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("duplicate route in one host group did not panic")
			}
		}()
		r2 := New()
		r2.Host("a.com").Handle("GET", "/", echo(""))
		r2.Host("A.COM").Handle("GET", "/", echo(""))
	}()
}

func TestHostRouteTable(t *testing.T) {
	r := New()
	r.Handle("GET", "/healthz", echo(""))
	r.Mount("/assets", echo(""))
	g := r.Host("{site}.platform.com")
	g.Handle("GET", "/", echo(""), WithName("store.home"))
	g.Mount("/files", echo(""))
	r.Host("*").Handle("GET", "/", echo(""))
	var got []string
	for _, rt := range r.RouteTable() {
		got = append(got, rt.Method+" "+rt.Host+" "+rt.Path)
	}
	want := []string{
		"GET  /healthz",
		"GET {site}.platform.com /",
		"GET * /",
		"ANY  /assets/",
		"ANY {site}.platform.com /files/",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("RouteTable:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if n := len(r.Routes()); n != 5 {
		t.Fatalf("Routes() len = %d", n)
	}
}

func TestAbsURL(t *testing.T) {
	r := New()
	r.Handle("GET", "/healthz", echo(""), WithName("health"))
	r.Host("Admin.Platform.com").Handle("GET", "/users/{id}", echo(""), WithName("admin.user"))
	r.Host("{site:[a-z0-9-]{3,40}}.platform.com").Handle("GET", "/orders/{id}", echo(""), WithName("order"))
	r.Host("{a}.{b}.example.com").Handle("GET", "/", echo(""), WithName("two"))
	r.Host("*").Handle("GET", "/p/{slug}", echo(""), WithName("custom"))
	r.Host("[::1]").Handle("GET", "/", echo(""), WithName("v6"))
	r2 := New(WithURLScheme("http"))
	r2.Host("app.localhost").Handle("GET", "/", echo(""), WithName("home"))

	ok := []struct {
		got  func() (string, error)
		want string
	}{
		{func() (string, error) { return r.AbsURL("admin.user", "id", "7") }, "https://admin.platform.com/users/7"},
		{func() (string, error) { return r.AbsURL("order", "site", "Acme", "id", "a b") }, "https://acme.platform.com/orders/a%20b"},
		{func() (string, error) { return r.AbsURL("order", "id", "1", "site", "acme") }, "https://acme.platform.com/orders/1"},
		{func() (string, error) { return r.AbsURL("two", "a", "x", "b", "y") }, "https://x.y.example.com/"},
		{func() (string, error) { return r.AbsURL("v6") }, "https://[::1]/"},
		{func() (string, error) { return r2.AbsURL("home") }, "http://app.localhost/"},
		{func() (string, error) { return r.AbsURLOn("Shop.Brand.com.", "custom", "slug", "hat") }, "https://shop.brand.com/p/hat"},
		{func() (string, error) { return r.AbsURLOn("localhost:8080", "health") }, "https://localhost:8080/healthz"},
		{func() (string, error) { return r.AbsURLOn("[::1]:8443", "health") }, "https://[::1]:8443/healthz"},
		{func() (string, error) { return r.AbsURLOn("other.com", "admin.user", "id", "1") }, "https://other.com/users/1"},
	}
	for i, tt := range ok {
		got, err := tt.got()
		if err != nil || got != tt.want {
			t.Errorf("case %d: %q, %v; want %q", i, got, err, tt.want)
		}
	}
	bad := []func() (string, error){
		func() (string, error) { return r.AbsURL("nope") },
		func() (string, error) { return r.AbsURL("health") },
		func() (string, error) { return r.AbsURL("custom", "slug", "x") },
		func() (string, error) { return r.AbsURL("order", "id", "1") },
		func() (string, error) { return r.AbsURL("order", "site", "ab", "id", "1") },
		func() (string, error) { return r.AbsURL("order", "site", "a.b.c", "id", "1") },
		func() (string, error) { return r.AbsURL("order", "site", "acme") },
		func() (string, error) { return r.AbsURL("order", "site", "acme", "id") },
		func() (string, error) { return r.AbsURL("order", "site", "acme", "id", "1", "x", "y") },
		func() (string, error) { return r.AbsURL("two", "a", "-x", "b", "y") },
		func() (string, error) { return r.AbsURL("two", "a", "", "b", "y") },
		func() (string, error) { return r.AbsURLOn("bad_host", "health") },
		func() (string, error) { return r.AbsURLOn("", "health") },
		func() (string, error) { return r.AbsURLOn("ok.com", "nope") },
		func() (string, error) { return r.AbsURLOn("ok.com", "custom") },
		func() (string, error) { return r.AbsURLOn("ok.com", "order", "site", "acme", "id", "1") },
	}
	for i, fn := range bad {
		if got, err := fn(); err == nil {
			t.Errorf("bad case %d: %q, want error", i, got)
		}
	}
}

type hostFake struct {
	*fakeExchange
	host string
}

func (f *hostFake) Host() string { return f.host }

func TestServeFastHostParity(t *testing.T) {
	build := func(opts ...Option) *Router {
		r := New(opts...)
		GetText(r, "", "/healthz", hostEcho("health"))
		GetText(r.Host("admin.platform.com"), "", "/", hostEcho("admin"))
		GetJSON(r.Host("{site}.platform.com"), "", "/o/{id}", func(c *Ctx, _ *fastIn) (map[string]string, error) {
			return map[string]string{"site": c.Param("site"), "id": c.Param("id"), "pattern": c.HostPattern(), "host": c.Host()}, nil
		})
		GetText(r.Host("*"), "", "/", hostEcho("any"))
		r.Host("std.com").Handle("GET", "/", echo("std"))
		return r
	}
	tests := []struct {
		strict     bool
		host, path string
		fast       bool
	}{
		{false, "admin.platform.com", "/", true},
		{false, "ADMIN.platform.com:80", "/", true},
		{false, "acme.platform.com", "/o/5", true},
		{false, "custom.brand.com", "/", true},
		{false, "acme.platform.com", "/healthz", true},
		{false, "", "/healthz", true},
		{true, "acme.platform.com", "/healthz", false},
		{true, "custom.brand.com", "/healthz", false},
		{false, "bad_host", "/healthz", false},
		{false, "", "/", false},
		{false, "std.com", "/", false},
		{false, "acme.platform.com", "/missing", false},
	}
	for _, tt := range tests {
		var opts []Option
		if tt.strict {
			opts = append(opts, WithHostFallthrough(false))
		}
		r := build(opts...)
		want := doHost(r, "GET", tt.host, tt.path)

		x := &hostFake{fakeExchange: newFake("GET", tt.path), host: tt.host}
		served := r.ServeFast(x, nil)
		if served != tt.fast {
			t.Errorf("strict=%v %s%s: served=%v, want %v", tt.strict, tt.host, tt.path, served, tt.fast)
			continue
		}
		if !served {
			continue
		}
		if x.status != want.Code || x.body.String() != want.Body.String() || x.ctype != want.Header().Get("Content-Type") {
			t.Errorf("strict=%v %s%s: fast %d %q %q, http %d %q %q", tt.strict, tt.host, tt.path,
				x.status, x.ctype, x.body.String(), want.Code, want.Header().Get("Content-Type"), want.Body.String())
		}
	}

	r := build()
	if r.ServeFast(newFake("GET", "/healthz"), nil) {
		t.Error("exchange without Host() was served on a host-aware router")
	}
}
