package domains

import (
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"net/netip"
)

// AskTokenHeader is the header AskHandler reads the WithAskToken secret
// from. Ship's Caddy loopback site sets it.
const AskTokenHeader = "X-Ship-Ask-Token"

// AskOption configures AskHandler.
type AskOption func(*ask)

type ask struct {
	token     string
	hasToken  bool
	peers     []netip.Prefix
	allowHost func(string) bool
	noGuard   bool
}

// WithAskToken requires the X-Ship-Ask-Token header to equal token,
// compared in constant time. An empty token panics.
func WithAskToken(token string) AskOption {
	if token == "" {
		panic("domains: WithAskToken needs a non-empty token")
	}
	return func(a *ask) { a.token, a.hasToken = token, true }
}

// WithAskPeers requires the caller's address (RemoteAddr) to be in one of
// cidrs. An invalid CIDR panics. IPv4-mapped IPv6 addresses are compared
// as IPv4.
func WithAskPeers(cidrs ...string) AskOption {
	ps := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			panic("domains: WithAskPeers: " + err.Error())
		}
		if p.Addr().Is4In6() {
			p = netip.PrefixFrom(p.Addr().Unmap(), max(p.Bits()-96, 0))
		}
		ps = append(ps, p.Masked())
	}
	return func(a *ask) { a.peers = append(a.peers, ps...) }
}

// WithAllowHost approves hosts fn returns true for, such as the platform's
// static hosts, in addition to store-backed domains. It approves names; it
// does not authenticate the caller, so it is not a guard.
func WithAllowHost(fn func(host string) bool) AskOption {
	return func(a *ask) { a.allowHost = fn }
}

// WithInsecureNoGuard lets AskHandler answer callers with neither
// WithAskToken nor WithAskPeers configured. Use it in local development
// only.
func WithInsecureNoGuard() AskOption { return func(a *ask) { a.noGuard = true } }

// AskHandler answers Caddy's on-demand TLS ask: GET ?domain=<name> gets an
// empty 200 when a certificate may be issued for name, and an empty 403
// or 404 otherwise.
//
// Every configured guard must pass, or the answer is 403. With neither
// WithAskToken nor WithAskPeers the answer is always 403 unless
// WithInsecureNoGuard is set.
//
// A name is approved when WithAllowHost approves it, or when it resolves
// to a verified, active, or degraded domain. IP literals, names that are
// not valid DNS host names, unknown names, and pending or suspended
// domains get 404; a Store failure gets 503. Lookups go through r, so a
// scan of random names costs one Store query per name per negative TTL.
func AskHandler(r *Resolver, opts ...AskOption) http.Handler {
	var a ask
	for _, o := range opts {
		o(&a)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if !a.guarded(req) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		h, ok := askHost(req.URL.Query().Get("domain"))
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if a.allowHost != nil && a.allowHost(h) {
			w.WriteHeader(http.StatusOK)
			return
		}
		d, err := r.resolve(req.Context(), h)
		switch {
		case err == nil && d.Issuable():
			w.WriteHeader(http.StatusOK)
		case err == nil, errors.Is(err, ErrNotFound):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
}

func (a *ask) guarded(req *http.Request) bool {
	if !a.hasToken && len(a.peers) == 0 {
		return a.noGuard
	}
	if a.hasToken {
		got := req.Header.Get(AskTokenHeader)
		if subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
			return false
		}
	}
	if len(a.peers) > 0 {
		ip, ok := peerIP(req.RemoteAddr)
		if !ok {
			return false
		}
		in := false
		for _, p := range a.peers {
			if p.Contains(ip) {
				in = true
				break
			}
		}
		if !in {
			return false
		}
	}
	return true
}

func peerIP(remote string) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(remote)
	if err != nil {
		host = remote
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap().WithZone(""), true
}
