package domains

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"testing"
)

const tok = "nbswy3dpeb3w64tmmqqq"

var (
	ingress4 = netip.MustParseAddr("203.0.113.10")
	ingress6 = netip.MustParseAddr("2001:db8::10")
)

func verifier(t *testing.T, zone map[string]rec) *Verifier {
	t.Helper()
	return &Verifier{
		Resolver: startDNS(t, zone),
		Target:   "sites.platform.com",
		IPv4:     []netip.Addr{ingress4},
		IPv6:     []netip.Addr{ingress6},
	}
}

func codes(r Result) []string {
	var out []string
	for _, p := range r.Problems {
		out = append(out, p.Code)
	}
	return out
}

var sites = rec{a: []string{"203.0.113.10"}, aaaa: []string{"2001:db8::10"}}

func TestVerify(t *testing.T) {
	ownership := rec{txt: []string{"unrelated=1", tok}}
	for _, c := range []struct {
		name          string
		d             Domain
		zone          map[string]rec
		owned, routed bool
		problems      []string
		// anyProblems skips the exact codes: after a SERVFAIL, Go's resolver
		// may walk the search list and report not-found instead.
		anyProblems bool
	}{
		{
			name: "subdomain CNAME to target",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":                {cname: "sites.platform.com"},
				"sites.platform.com":            sites,
				"_fletch-verify.shop.brand.com": ownership,
			},
			owned: true, routed: true,
		},
		{
			name: "subdomain CNAME target is case- and dot-insensitive",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":                {cname: "Sites.Platform.com"},
				"sites.platform.com":            sites,
				"_fletch-verify.shop.brand.com": ownership,
			},
			owned: true, routed: true,
		},
		{
			name: "subdomain CNAME elsewhere",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":                {cname: "old.host.net"},
				"old.host.net":                  {a: []string{"198.51.100.7"}},
				"_fletch-verify.shop.brand.com": ownership,
			},
			owned: true, routed: false,
			problems: []string{ProblemAMismatch, ProblemCNAMEMismatch},
		},
		{
			name: "subdomain flattened to ingress addresses",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":                sites,
				"_fletch-verify.shop.brand.com": ownership,
			},
			owned: true, routed: true,
		},
		{
			name: "subdomain flattened to a foreign address",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":                {a: []string{"203.0.113.10", "198.51.100.7"}},
				"_fletch-verify.shop.brand.com": ownership,
			},
			owned: true, routed: false,
			problems: []string{ProblemAMismatch},
		},
		{
			name: "apex A and AAAA on ingress",
			d:    Domain{Host: "brand.com", Apex: true, Token: tok},
			zone: map[string]rec{
				"brand.com":                sites,
				"_fletch-verify.brand.com": ownership,
			},
			owned: true, routed: true,
		},
		{
			name: "apex A only",
			d:    Domain{Host: "brand.com", Apex: true, Token: tok},
			zone: map[string]rec{
				"brand.com":                {a: []string{"203.0.113.10"}},
				"_fletch-verify.brand.com": ownership,
			},
			owned: true, routed: true,
		},
		{
			name: "apex stray AAAA",
			d:    Domain{Host: "brand.com", Apex: true, Token: tok},
			zone: map[string]rec{
				"brand.com":                {a: []string{"203.0.113.10"}, aaaa: []string{"2001:db8::99"}},
				"_fletch-verify.brand.com": ownership,
			},
			owned: true, routed: false,
			problems: []string{ProblemAAAAElsewhere},
		},
		{
			name: "apex ignores Target",
			d:    Domain{Host: "brand.com", Apex: true, Token: tok},
			zone: map[string]rec{
				"brand.com":                {a: []string{"198.51.100.7"}},
				"_fletch-verify.brand.com": ownership,
			},
			owned: true, routed: false,
			problems: []string{ProblemAMismatch},
		},
		{
			name: "no ownership record",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":     {cname: "sites.platform.com"},
				"sites.platform.com": sites,
			},
			owned: false, routed: true,
			problems: []string{ProblemTXTMissing},
		},
		{
			name: "ownership record with another token",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":                {cname: "sites.platform.com"},
				"sites.platform.com":            sites,
				"_fletch-verify.shop.brand.com": {txt: []string{"aaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			},
			owned: false, routed: true,
			problems: []string{ProblemTXTMissing},
		},
		{
			name: "domain without a token is never owned",
			d:    Domain{Host: "shop.brand.com"},
			zone: map[string]rec{
				"shop.brand.com":                {cname: "sites.platform.com"},
				"sites.platform.com":            sites,
				"_fletch-verify.shop.brand.com": {txt: []string{""}},
			},
			owned: false, routed: true,
			problems: []string{ProblemTXTMissing},
		},
		{
			name:     "nothing published",
			d:        Domain{Host: "shop.brand.com", Token: tok},
			zone:     map[string]rec{},
			problems: []string{ProblemTXTMissing, ProblemNoAddress},
		},
		{
			name: "server failure",
			d:    Domain{Host: "shop.brand.com", Token: tok},
			zone: map[string]rec{
				"shop.brand.com":                {servfail: true},
				"_fletch-verify.shop.brand.com": {servfail: true},
			},
			anyProblems: true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := verifier(t, c.zone).Verify(t.Context(), c.d)
			if r.Owned != c.owned || r.Routed != c.routed {
				t.Errorf("owned, routed = %v, %v; want %v, %v (%+v)", r.Owned, r.Routed, c.owned, c.routed, r.Problems)
			}
			if c.anyProblems {
				if len(r.Problems) == 0 {
					t.Error("no problems reported")
				}
				return
			}
			got := codes(r)
			slices.Sort(got)
			want := slices.Clone(c.problems)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("problems = %v, want %v (%+v)", got, want, r.Problems)
			}
		})
	}
}

func TestVerifyCustomTXTLabel(t *testing.T) {
	v := verifier(t, map[string]rec{"_acme-own.brand.com": {txt: []string{tok}}, "brand.com": sites})
	v.TXTLabel = "_acme-own"
	if r := v.Verify(t.Context(), Domain{Host: "brand.com", Apex: true, Token: tok}); !r.Owned || !r.Routed {
		t.Fatalf("result = %+v", r)
	}
}

// probeClient sends every request to srv, whatever the URL's host, so the
// probe sees the domain's Host header.
func probeClient(srv *httptest.Server) *http.Client {
	c := srv.Client()
	tr := c.Transport.(*http.Transport).Clone()
	addr := srv.Listener.Addr().String()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	tr.DialTLSContext = nil
	c.Transport = tr
	return c
}

func TestVerifyHTTPProbe(t *testing.T) {
	store := memStore{"shop.brand.com": {Host: "shop.brand.com", Token: tok, State: StatePendingDNS}}
	srv := httptest.NewServer(WellKnownHandler(NewResolver(store)))
	t.Cleanup(srv.Close)
	opaque := map[string]rec{
		"shop.brand.com":                {a: []string{"104.16.0.1"}},
		"_fletch-verify.shop.brand.com": {txt: []string{tok}},
		"brand.com":                     {a: []string{"203.0.113.10"}, aaaa: []string{"2001:db8::99"}},
	}

	v := verifier(t, opaque)
	v.HTTPProbe = probeClient(srv)
	if r := v.Verify(t.Context(), Domain{Host: "shop.brand.com", Token: tok}); !r.Owned || !r.Routed || len(r.Problems) != 0 {
		t.Errorf("probe through opaque DNS = %+v, want owned and routed", r)
	}

	if r := v.Verify(t.Context(), Domain{Host: "shop.brand.com", Token: "bbbbbbbbbbbbbbbbbbbbbbbbbb"}); r.Routed || !slices.Contains(codes(r), ProblemHTTPProbeFailed) {
		t.Errorf("probe with a token the app does not hold = %+v, want http_probe_failed", r)
	}

	if r := v.Verify(t.Context(), Domain{Host: "brand.com", Apex: true, Token: tok}); r.Routed || slices.Contains(codes(r), ProblemHTTPProbeFailed) {
		t.Errorf("stray AAAA with probe = %+v, want unrouted without a probe", r)
	}
}

func TestProbeHTTPS(t *testing.T) {
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(tlsSrv.Close)
	plain := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(plain.Close)

	v := &Verifier{HTTPProbe: probeClient(tlsSrv)}
	if err := v.ProbeHTTPS(t.Context(), "shop.example.com"); err != nil {
		t.Errorf("trusted certificate: %v", err)
	}
	untrusted := &Verifier{HTTPProbe: &http.Client{Transport: probeClient(tlsSrv).Transport.(*http.Transport).Clone()}}
	untrusted.HTTPProbe.Transport.(*http.Transport).TLSClientConfig = nil
	if err := untrusted.ProbeHTTPS(t.Context(), "shop.example.com"); err == nil {
		t.Error("untrusted certificate: no error")
	}
	noTLS := &Verifier{HTTPProbe: probeClient(plain)}
	if err := noTLS.ProbeHTTPS(t.Context(), "shop.example.com"); err == nil {
		t.Error("no TLS listener: no error")
	}
	if err := v.ProbeHTTPS(t.Context(), "10.0.0.1"); err != ErrInvalidHost {
		t.Errorf("IP literal: %v, want ErrInvalidHost", err)
	}
}

func TestWellKnownHandler(t *testing.T) {
	store := memStore{"shop.brand.com": {Host: "shop.brand.com", Token: tok, State: StatePendingDNS}}
	h := WellKnownHandler(NewResolver(store))
	for _, c := range []struct {
		method, host, path string
		code               int
	}{
		{"GET", "shop.brand.com", WellKnownPrefix + tok, 200},
		{"GET", "SHOP.brand.com:80", WellKnownPrefix + tok, 200},
		{"GET", "shop.brand.com", WellKnownPrefix + "wrong", 404},
		{"GET", "shop.brand.com", WellKnownPrefix, 404},
		{"GET", "shop.brand.com", WellKnownPrefix + tok + "/x", 404},
		{"GET", "other.brand.com", WellKnownPrefix + tok, 404},
		{"GET", "10.0.0.1", WellKnownPrefix + tok, 404},
		{"POST", "shop.brand.com", WellKnownPrefix + tok, 404},
	} {
		req := httptest.NewRequest(c.method, "http://x"+c.path, nil)
		req.Host = c.host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != c.code {
			t.Errorf("%s %s%s = %d, want %d", c.method, c.host, c.path, rec.Code, c.code)
		}
		if c.code == 200 && rec.Body.String() != tok {
			t.Errorf("body = %q", rec.Body.String())
		}
	}
}
