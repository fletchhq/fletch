package router

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

func hostInfoRouter(opts ...Option) *Router {
	rt := New(opts...)
	h := http.NotFoundHandler()
	rt.Handle("GET", "/healthz", h)
	rt.Host("*").Handle("GET", "/", h)
	rt.Host("{site}.example.com").Handle("GET", "/", h)
	rt.Host("{site}.{region}.example.com").Handle("GET", "/", h)
	rt.Host("{t}.shop.example.com").Handle("GET", "/", h)
	rt.Host("zeta.example.com").Handle("GET", "/", h)
	rt.Host("admin.example.com").Handle("GET", "/", h)
	return rt
}

func TestHostGroupsPrecedenceOrder(t *testing.T) {
	var got []string
	for _, g := range hostInfoRouter().HostGroups() {
		got = append(got, g.Kind+":"+g.Pattern)
	}
	want := []string{"exact:admin.example.com", "exact:zeta.example.com", "param:{t}.shop.example.com", "param:{site}.example.com", "param:{site}.{region}.example.com", "any:*"}
	if !slices.Equal(got, want) {
		t.Fatalf("groups = %v", got)
	}
	if g := New().HostGroups(); g == nil || len(g) != 0 {
		t.Fatalf("host-blind groups = %#v", g)
	}
}

func TestHostFallthroughAndForwardedInfo(t *testing.T) {
	if !New().HostFallthrough() || New(WithHostFallthrough(false)).HostFallthrough() {
		t.Error("HostFallthrough does not follow WithHostFallthrough")
	}
	if f := New().Forwarded(); f.Enabled || f.Trusted == nil {
		t.Errorf("default forwarded = %+v", f)
	}
	f := New(WithForwarded([]string{"10.0.0.0/8"}, WithForwardedHost())).Forwarded()
	if !f.Enabled || f.Proto || !f.Host || !slices.Equal(f.Trusted, []string{"10.0.0.0/8"}) {
		t.Errorf("forwarded = %+v", f)
	}
}

func TestRoutesForUsesTheHostMatcher(t *testing.T) {
	paths := func(rt *Router, host string) []string {
		t.Helper()
		routes, err := rt.RoutesFor(host)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range routes {
			out = append(out, r.Host+" "+r.Path)
		}
		return out
	}
	rt := hostInfoRouter()
	for host, want := range map[string][]string{
		"admin.example.com":    {" /healthz", "admin.example.com /"},
		"ADMIN.example.com:80": {" /healthz", "admin.example.com /"},
		"acme.example.com":     {" /healthz", "{site}.example.com /"},
		"a.eu.example.com":     {" /healthz", "{site}.{region}.example.com /"},
		"other.net":            {" /healthz", "* /"},
		"10.0.0.1":             {" /healthz", "* /"},
	} {
		if got := paths(rt, host); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", host, got, want)
		}
	}
	strict := hostInfoRouter(WithHostFallthrough(false))
	if got := paths(strict, "admin.example.com"); !slices.Equal(got, []string{"admin.example.com /"}) {
		t.Errorf("strict: %v", got)
	}
	if _, err := rt.RoutesFor("bad host"); err == nil {
		t.Error("invalid host accepted")
	}
	blind := New()
	blind.Handle("GET", "/x", http.NotFoundHandler())
	if got := paths(blind, "anything.example"); !slices.Equal(got, []string{" /x"}) {
		t.Errorf("host-blind: %v", got)
	}
}

func TestRoutesForSortsParamGroupsBeforeFreeze(t *testing.T) {
	rt := New()
	h := http.NotFoundHandler()
	rt.Host("{site}.{region}.example.com").Handle("GET", "/", h)
	rt.Host("{t}.shop.example.com").Handle("GET", "/", h)
	check := func(stage string) {
		t.Helper()
		routes, err := rt.RoutesFor("foo.shop.example.com")
		if err != nil {
			t.Fatal(err)
		}
		if len(routes) != 1 || routes[0].Host != "{t}.shop.example.com" {
			t.Fatalf("%s: %+v", stage, routes)
		}
	}
	check("before ServeHTTP")
	rt.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "http://foo.shop.example.com/", nil))
	check("after ServeHTTP")
}
