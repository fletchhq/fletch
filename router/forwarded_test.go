package router

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func fwdReq(peer string, hdr map[string]string) *http.Request {
	r := httptest.NewRequest("GET", "http://app.local/", nil)
	r.RemoteAddr = peer
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	return r
}

type fwdSeen struct {
	host, scheme, proto string
	trusted             bool
}

func runFwd(mw func(http.Handler) http.Handler, r *http.Request) fwdSeen {
	var s fwdSeen
	mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.host, s.scheme = r.Host, r.URL.Scheme
		s.proto, s.trusted = TrustedProto(r)
	})).ServeHTTP(httptest.NewRecorder(), r)
	return s
}

func TestForwardedUntrustedPeerIgnored(t *testing.T) {
	mw := ForwardedHeaders(PrivateRanges, WithForwardedProto(), WithForwardedHost())
	for _, peer := range []string{"203.0.113.9:1234", "203.0.113.9", "not-an-addr"} {
		s := runFwd(mw, fwdReq(peer, map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "admin.platform.com"}))
		if s.host != "app.local" || s.scheme != "http" || s.trusted {
			t.Fatalf("%s: %+v", peer, s)
		}
	}
}

func TestForwardedProtoOnly(t *testing.T) {
	mw := ForwardedHeaders([]string{"10.0.0.0/8"}, WithForwardedProto())
	s := runFwd(mw, fwdReq("10.1.2.3:80", map[string]string{"X-Forwarded-Proto": "HTTPS", "X-Forwarded-Host": "admin.platform.com"}))
	if s.host != "app.local" || s.scheme != "https" || s.proto != "https" || !s.trusted {
		t.Fatalf("%+v", s)
	}
}

func TestForwardedNoOptionsNoChange(t *testing.T) {
	s := runFwd(ForwardedHeaders(PrivateRanges), fwdReq("10.1.2.3:80", map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-Host": "x.com"}))
	if s.host != "app.local" || s.trusted {
		t.Fatalf("%+v", s)
	}
}

func TestForwardedInvalidValues(t *testing.T) {
	mw := ForwardedHeaders(PrivateRanges, WithForwardedProto(), WithForwardedHost())
	for _, h := range []string{"bad host", "a/b.com", "", "-x.com", "é.com", "a.com\r\nX: y"} {
		s := runFwd(mw, fwdReq("127.0.0.1:1", map[string]string{"X-Forwarded-Proto": "ftp", "X-Forwarded-Host": h}))
		if s.host != "app.local" || s.scheme != "http" || s.trusted {
			t.Fatalf("%q: %+v", h, s)
		}
	}
}

func TestForwardedChainAndPeers(t *testing.T) {
	mw := ForwardedHeaders(PrivateRanges, WithForwardedProto(), WithForwardedHost())
	hdr := map[string]string{"X-Forwarded-Proto": "http, https", "X-Forwarded-Host": "evil.example, Shop.Example.com"}
	for _, peer := range []string{"10.0.0.1:1", "172.16.5.5:1", "172.31.255.255", "192.168.1.1:9", "127.0.0.1:1", "[::1]:80", "[fd00::1]:80", "[::ffff:10.0.0.1]:80", "::ffff:192.168.0.1"} {
		s := runFwd(mw, fwdReq(peer, hdr))
		if s.host != "Shop.Example.com" || s.scheme != "https" || !s.trusted {
			t.Fatalf("%s: %+v", peer, s)
		}
	}
	for _, peer := range []string{"172.32.0.1:1", "11.0.0.1:1", "[2001:db8::1]:1", "[::ffff:8.8.8.8]:1"} {
		if s := runFwd(mw, fwdReq(peer, hdr)); s.trusted || s.host != "app.local" {
			t.Fatalf("%s: %+v", peer, s)
		}
	}
}

func TestForwardedInvalidCIDRPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	ForwardedHeaders([]string{"nope"})
}

func fwdRouter(opts ...Option) *Router {
	r := New(opts...)
	GetText(r.Host("admin.platform.com"), "", "/", func(c *Ctx, _ *fastIn) (string, error) { return "admin", nil })
	GetText(r.Host("*"), "", "/", func(c *Ctx, _ *fastIn) (string, error) { return "any", nil })
	return r
}

func TestWithForwardedHostMatchesBeforeHostLookup(t *testing.T) {
	get := func(rt *Router, peer string) string {
		req := fwdReq(peer, map[string]string{"X-Forwarded-Host": "admin.platform.com"})
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		return rec.Body.String()
	}
	if got := get(fwdRouter(WithForwarded(PrivateRanges, WithForwardedHost())), "10.0.0.1:1"); got != "admin" {
		t.Fatal(got)
	}
	if got := get(fwdRouter(WithForwarded(PrivateRanges, WithForwardedHost())), "203.0.113.1:1"); got != "any" {
		t.Fatal(got)
	}
	if got := get(fwdRouter(WithForwarded(PrivateRanges, WithForwardedProto())), "10.0.0.1:1"); got != "any" {
		t.Fatal(got)
	}
	if got := get(fwdRouter(), "10.0.0.1:1"); got != "any" {
		t.Fatal(got)
	}
}

func TestServeFastDefersWithForwarded(t *testing.T) {
	mk := func(opts ...Option) *Router {
		r := New(opts...)
		GetText(r, "", "/t", func(c *Ctx, _ *fastIn) (string, error) { return "ok", nil })
		return r
	}
	if !mk().ServeFast(newFake("GET", "/t"), nil) {
		t.Skip("route not on fast path without WithForwarded")
	}
	if mk(WithForwarded(PrivateRanges, WithForwardedProto())).ServeFast(newFake("GET", "/t"), nil) {
		t.Fatal("ServeFast served despite WithForwarded")
	}
}

func TestForwardedRightmostValueWins(t *testing.T) {
	mw := ForwardedHeaders(PrivateRanges, WithForwardedProto(), WithForwardedHost())
	multi := func(proto, host []string) *http.Request {
		r := fwdReq("10.0.0.1:1", nil)
		r.Header["X-Forwarded-Proto"] = proto
		r.Header["X-Forwarded-Host"] = host
		return r
	}
	cases := []struct {
		name        string
		r           *http.Request
		scheme, hst string
	}{
		{"proto comma", fwdReq("10.0.0.1:1", map[string]string{"X-Forwarded-Proto": "https, http"}), "http", "app.local"},
		{"proto lines", multi([]string{"https", "http"}, nil), "http", "app.local"},
		{"proto trailing empty", fwdReq("10.0.0.1:1", map[string]string{"X-Forwarded-Proto": "http, https, "}), "https", "app.local"},
		{"host comma", fwdReq("10.0.0.1:1", map[string]string{"X-Forwarded-Host": "admin.platform.com, shop.example.com"}), "http", "shop.example.com"},
		{"host lines", multi(nil, []string{"admin.platform.com", "shop.example.com"}), "http", "shop.example.com"},
	}
	for _, c := range cases {
		s := runFwd(mw, c.r)
		if s.scheme != c.scheme || s.host != c.hst {
			t.Fatalf("%s: %+v", c.name, s)
		}
		if c.scheme == "http" && s.proto == "https" {
			t.Fatalf("%s: spoofed https accepted", c.name)
		}
	}
}
