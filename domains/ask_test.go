package domains

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func askStore() *countStore {
	return newCountStore(
		Domain{Host: "ready.brand.com", State: StateVerified},
		Domain{Host: "shop.brand.com", State: StateActive},
		Domain{Host: "slow.brand.com", State: StateDegraded},
		Domain{Host: "new.brand.com", State: StatePendingDNS},
		Domain{Host: "off.brand.com", State: StateSuspended},
	)
}

type askReq struct {
	domain, token, remote, method string
	rawQuery                      string
}

func doAsk(h http.Handler, a askReq) *httptest.ResponseRecorder {
	method := a.method
	if method == "" {
		method = http.MethodGet
	}
	q := a.rawQuery
	if q == "" {
		q = "domain=" + url.QueryEscape(a.domain)
	}
	req := httptest.NewRequest(method, "http://127.0.0.1:5455/_fletch/tls/ask?"+q, nil)
	if a.token != "" {
		req.Header.Set(AskTokenHeader, a.token)
	}
	req.RemoteAddr = "10.1.2.3:51000"
	if a.remote != "" {
		req.RemoteAddr = a.remote
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestAskHandlerDomains(t *testing.T) {
	s := askStore()
	h := AskHandler(NewResolver(s), WithAskToken("s3cret"))
	for _, c := range []struct {
		domain string
		want   int
	}{
		{"ready.brand.com", 200},
		{"shop.brand.com", 200},
		{"SLOW.brand.com.", 200},
		{"new.brand.com", 404},
		{"off.brand.com", 404},
		{"unknown.brand.com", 404},
		{"203.0.113.10", 404},
		{"2001:db8::1", 404},
		{"[2001:db8::1]", 404},
		{"::ffff:10.0.0.1", 404},
		{"shop.brand.com:443", 404},
		{"bücher.example", 404},
		{"xn--bcher-kva.example", 404},
		{"*.brand.com", 404},
		{"shop..brand.com", 404},
		{"-shop.brand.com", 404},
		{"shop_x.brand.com", 404},
		{"x.1234", 404},
		{"", 404},
	} {
		rec := doAsk(h, askReq{domain: c.domain, token: "s3cret"})
		if rec.Code != c.want {
			t.Errorf("ask %q = %d, want %d", c.domain, rec.Code, c.want)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("ask %q wrote a body %q", c.domain, rec.Body.String())
		}
	}
	if n := s.n("203.0.113.10") + s.n("bücher.example") + s.n("shop.brand.com:443"); n != 0 {
		t.Errorf("rejected names reached the store %d times", n)
	}
}

func TestAskHandlerGuards(t *testing.T) {
	r := NewResolver(askStore())
	tokenOnly := AskHandler(r, WithAskToken("s3cret"))
	peersOnly := AskHandler(r, WithAskPeers("10.0.0.0/8", "fd00::/8"))
	both := AskHandler(r, WithAskToken("s3cret"), WithAskPeers("127.0.0.1/32"))
	unguarded := AskHandler(r)
	allowOnly := AskHandler(r, WithAllowHost(func(string) bool { return true }))
	insecure := AskHandler(r, WithInsecureNoGuard())
	ok := "shop.brand.com"
	for _, c := range []struct {
		name string
		h    http.Handler
		req  askReq
		want int
	}{
		{"token: right", tokenOnly, askReq{domain: ok, token: "s3cret"}, 200},
		{"token: missing", tokenOnly, askReq{domain: ok}, 403},
		{"token: wrong", tokenOnly, askReq{domain: ok, token: "s3cres"}, 403},
		{"token: prefix", tokenOnly, askReq{domain: ok, token: "s3cretX"}, 403},
		{"token: guard runs before the name", tokenOnly, askReq{domain: "10.0.0.1"}, 403},
		{"peers: inside v4", peersOnly, askReq{domain: ok, remote: "10.9.9.9:1"}, 200},
		{"peers: inside v6", peersOnly, askReq{domain: ok, remote: "[fd12::1]:1"}, 200},
		{"peers: v4-mapped", peersOnly, askReq{domain: ok, remote: "[::ffff:10.9.9.9]:1"}, 200},
		{"peers: outside", peersOnly, askReq{domain: ok, remote: "192.0.2.1:1"}, 403},
		{"peers: outside v6", peersOnly, askReq{domain: ok, remote: "[2001:db8::1]:1"}, 403},
		{"peers: garbage RemoteAddr", peersOnly, askReq{domain: ok, remote: "nonsense"}, 403},
		{"both: both pass", both, askReq{domain: ok, token: "s3cret", remote: "127.0.0.1:9"}, 200},
		{"both: peer only", both, askReq{domain: ok, remote: "127.0.0.1:9"}, 403},
		{"both: token only", both, askReq{domain: ok, token: "s3cret", remote: "10.0.0.1:9"}, 403},
		{"unguarded fails closed", unguarded, askReq{domain: ok}, 403},
		{"allow-host is not a guard", allowOnly, askReq{domain: ok}, 403},
		{"insecure opt-in", insecure, askReq{domain: ok}, 200},
		{"insecure still rejects unknown", insecure, askReq{domain: "nope.brand.com"}, 404},
		{"method", tokenOnly, askReq{domain: ok, token: "s3cret", method: http.MethodPost}, 405},
	} {
		if rec := doAsk(c.h, c.req); rec.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, rec.Code, c.want)
		}
	}
}

func TestAskHandlerAllowHost(t *testing.T) {
	s := askStore()
	var seen []string
	h := AskHandler(NewResolver(s), WithAskToken("t"), WithAllowHost(func(h string) bool {
		seen = append(seen, h)
		return h == "platform.com" || h == "admin.platform.com"
	}))
	for d, want := range map[string]int{
		"Platform.com.":      200,
		"admin.platform.com": 200,
		"x.platform.com":     404,
		"shop.brand.com":     200,
		"new.brand.com":      404,
		"10.0.0.1":           404,
	} {
		if rec := doAsk(h, askReq{domain: d, token: "t"}); rec.Code != want {
			t.Errorf("ask %q = %d, want %d", d, rec.Code, want)
		}
	}
	for _, h := range seen {
		if h == "10.0.0.1" || h == "Platform.com." {
			t.Errorf("WithAllowHost saw unnormalized or IP name %q", h)
		}
	}
	if s.n("platform.com") != 0 {
		t.Error("allowed host reached the store")
	}
}

func TestAskHandlerStoreFailure(t *testing.T) {
	s := askStore()
	s.err = errors.New("db down")
	if rec := doAsk(AskHandler(NewResolver(s), WithAskToken("t")), askReq{domain: "shop.brand.com", token: "t"}); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("store failure = %d, want 503", rec.Code)
	}
}

func TestAskHandlerScanUsesCache(t *testing.T) {
	s := askStore()
	h := AskHandler(NewResolver(s), WithAskToken("t"))
	for range 50 {
		doAsk(h, askReq{domain: "random-scan.example.net", token: "t"})
	}
	if n := s.n("random-scan.example.net"); n != 1 {
		t.Fatalf("store lookups = %d, want 1", n)
	}
}

func TestAskOptionPanics(t *testing.T) {
	for name, fn := range map[string]func(){
		"bad CIDR":    func() { WithAskPeers("10.0.0.0/33") },
		"not a CIDR":  func() { WithAskPeers("10.0.0.1") },
		"empty token": func() { WithAskToken("") },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: no panic", name)
				}
			}()
			fn()
		}()
	}
}

func TestAskPeersUnmapsMappedCIDR(t *testing.T) {
	h := AskHandler(NewResolver(askStore()), WithAskPeers("::ffff:10.0.0.0/104"))
	if rec := doAsk(h, askReq{domain: "shop.brand.com", remote: "10.4.4.4:1"}); rec.Code != 200 {
		t.Fatalf("v4 peer in a v4-mapped CIDR = %d", rec.Code)
	}
}
