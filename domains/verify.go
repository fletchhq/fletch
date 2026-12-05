package domains

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// The Problem codes Verify reports.
const (
	ProblemTXTMissing      = "txt_missing"
	ProblemCNAMEMismatch   = "cname_mismatch"
	ProblemAMismatch       = "a_mismatch"
	ProblemAAAAElsewhere   = "aaaa_elsewhere"
	ProblemNoAddress       = "no_address"
	ProblemDNSError        = "dns_error"
	ProblemHTTPProbeFailed = "http_probe_failed"
)

// Problem is one reason a check failed, for the tenant's setup screen.
type Problem struct {
	Code   string
	Detail string
}

// Result is what Verify found.
type Result struct {
	// Owned: the ownership TXT record carries the domain's token.
	Owned bool
	// Routed: the host reaches the platform's ingress.
	Routed   bool
	Problems []Problem
}

// Verifier checks a domain's DNS with a pure-Go resolver, so it works with
// CGO_ENABLED=0.
type Verifier struct {
	// Resolver does the lookups. Nil uses net.DefaultResolver; set PreferGo
	// and a Dial to a public resolver to skip stale local caches.
	Resolver *net.Resolver
	// Target is the name tenants CNAME subdomains to, such as
	// "sites.platform.com".
	Target string
	// IPv4 and IPv6 are the ingress addresses apex records must point at,
	// and the fallback for subdomains whose CNAME is flattened.
	IPv4 []netip.Addr
	IPv6 []netip.Addr
	// TXTLabel is the label the ownership record lives under. Default
	// "_fletch-verify".
	TXTLabel string
	// HTTPProbe, when set, fetches
	// http://<host>/.well-known/fletch-domain/<token> when DNS does not
	// prove routing; a 200 whose body holds the token proves it. It also
	// makes ProbeHTTPS's requests.
	HTTPProbe *http.Client
}

// WellKnownPrefix is the path WellKnownHandler serves tokens under.
const WellKnownPrefix = "/.well-known/fletch-domain/"

func (v *Verifier) resolver() *net.Resolver {
	if v.Resolver != nil {
		return v.Resolver
	}
	return net.DefaultResolver
}

// Verify checks ownership and routing of d.Host.
//
// Ownership: a TXT record at TXTLabel.<host> contains d.Token.
//
// Routing: for a subdomain, its CNAME resolves to Target, or else every A
// and AAAA address is an ingress address; for an apex, every A and AAAA
// address is an ingress address. Either way at least one address must
// exist. A stray AAAA (aaaa_elsewhere) fails routing even when the HTTP
// probe succeeds, because ACME validators prefer IPv6.
func (v *Verifier) Verify(ctx context.Context, d Domain) Result {
	var res Result
	res.Owned = v.owned(ctx, d, &res)
	var routing []Problem
	res.Routed = v.routed(ctx, d, &routing)
	if !res.Routed && v.HTTPProbe != nil && !slices.ContainsFunc(routing, func(p Problem) bool { return p.Code == ProblemAAAAElsewhere }) {
		if err := v.probeToken(ctx, d); err != nil {
			routing = append(routing, Problem{ProblemHTTPProbeFailed, err.Error()})
		} else {
			res.Routed, routing = true, nil
		}
	}
	res.Problems = append(res.Problems, routing...)
	return res
}

func (v *Verifier) owned(ctx context.Context, d Domain, res *Result) bool {
	label := v.TXTLabel
	if label == "" {
		label = "_fletch-verify"
	}
	name := label + "." + d.Host
	if d.Token == "" {
		res.Problems = append(res.Problems, Problem{ProblemTXTMissing, "the domain has no ownership token"})
		return false
	}
	txts, err := v.resolver().LookupTXT(ctx, name)
	if err != nil && !isNotFound(err) {
		res.Problems = append(res.Problems, Problem{ProblemDNSError, fmt.Sprintf("TXT %s: %v", name, err)})
		return false
	}
	for _, t := range txts {
		if strings.Contains(t, d.Token) {
			return true
		}
	}
	res.Problems = append(res.Problems, Problem{ProblemTXTMissing, fmt.Sprintf("no TXT record at %s holds the token (found %d)", name, len(txts))})
	return false
}

func (v *Verifier) routed(ctx context.Context, d Domain, problems *[]Problem) bool {
	if !d.Apex && v.Target != "" {
		cname, err := v.resolver().LookupCNAME(ctx, d.Host)
		got := strings.ToLower(strings.TrimSuffix(cname, "."))
		want := strings.ToLower(strings.TrimSuffix(v.Target, "."))
		if err == nil && got == want {
			return true
		}
		if ok := v.addressesOK(ctx, d.Host, problems); ok {
			return true
		}
		if err == nil && got != "" && got != d.Host {
			*problems = append(*problems, Problem{ProblemCNAMEMismatch, fmt.Sprintf("%s is a CNAME for %s, not %s", d.Host, got, want)})
		}
		return false
	}
	return v.addressesOK(ctx, d.Host, problems)
}

// addressesOK reports whether host has at least one address and every A
// and AAAA address is an ingress address.
func (v *Verifier) addressesOK(ctx context.Context, host string, problems *[]Problem) bool {
	addrs, err := v.resolver().LookupNetIP(ctx, "ip", host)
	if err != nil && !isNotFound(err) {
		*problems = append(*problems, Problem{ProblemDNSError, fmt.Sprintf("A/AAAA %s: %v", host, err)})
		return false
	}
	if len(addrs) == 0 {
		*problems = append(*problems, Problem{ProblemNoAddress, host + " has no A or AAAA record"})
		return false
	}
	ok := true
	for _, a := range addrs {
		a = a.Unmap()
		switch {
		case a.Is4() && !slices.Contains(v.IPv4, a):
			ok = false
			*problems = append(*problems, Problem{ProblemAMismatch, fmt.Sprintf("A %s points at %s, not an ingress address", host, a)})
		case a.Is6() && !slices.Contains(v.IPv6, a):
			ok = false
			*problems = append(*problems, Problem{ProblemAAAAElsewhere, fmt.Sprintf("AAAA %s points at %s, not an ingress address; remove it", host, a)})
		}
	}
	return ok
}

func isNotFound(err error) bool {
	var de *net.DNSError
	return errors.As(err, &de) && de.IsNotFound
}

func (v *Verifier) client() *http.Client {
	if v.HTTPProbe != nil {
		return v.HTTPProbe
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (v *Verifier) probeToken(ctx context.Context, d Domain) error {
	if d.Token == "" {
		return errors.New("the domain has no ownership token")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+d.Host+WellKnownPrefix+d.Token, nil)
	if err != nil {
		return err
	}
	resp, err := noRedirects(v.client()).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), d.Token) {
		return fmt.Errorf("GET %s: status %d without the token", req.URL, resp.StatusCode)
	}
	return nil
}

// ProbeHTTPS reports whether https://<host>/ completes a TLS handshake with
// a certificate the client trusts. Any HTTP status counts; redirects are
// not followed. A job calls it to move a verified domain to active once
// the ingress has a certificate.
func (v *Verifier) ProbeHTTPS(ctx context.Context, host string) error {
	h, ok := askHost(host)
	if !ok {
		return ErrInvalidHost
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://"+h+"/", nil)
	if err != nil {
		return err
	}
	resp, err := noRedirects(v.client()).Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

func noRedirects(c *http.Client) *http.Client {
	cc := *c
	cc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cc
}

// WellKnownHandler serves GET /.well-known/fletch-domain/<token> for the
// Verifier's HTTP probe: 200 with the token as the body when the request
// Host is a known domain (any state) with that token, and 404 otherwise.
// Mount it where every host reaches it, outside Resolver.Middleware, which
// would hide pending domains.
func WellKnownHandler(r *Resolver) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		token, ok := strings.CutPrefix(req.URL.Path, WellKnownPrefix)
		h, hok := requestHost(req.Host)
		if (req.Method != http.MethodGet && req.Method != http.MethodHead) || !ok || token == "" || strings.Contains(token, "/") || !hok {
			http.NotFound(w, req)
			return
		}
		d, err := r.resolve(req.Context(), h)
		if err != nil || d.Token == "" || subtle.ConstantTimeCompare([]byte(token), []byte(d.Token)) != 1 {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = io.WriteString(w, d.Token)
	})
}
