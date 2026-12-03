package router

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// TrustedProxies returns middleware that rewrites r.RemoteAddr to the real
// client address from X-Forwarded-For, but only when the connection's peer is
// inside one of the trusted networks. cidrs are CIDR prefixes or single IPs.
//
// The header is read right to left: addresses added by trusted proxies are
// skipped and the first untrusted one is the client, so a client cannot
// spoof an address by sending its own X-Forwarded-For. When every address is
// trusted, the leftmost is used. A request from an untrusted peer, or with
// no usable header, is passed through unchanged. TrustedProxies panics on a
// value that is neither a CIDR nor an IP.
func TrustedProxies(cidrs ...string) func(http.Handler) http.Handler {
	nets := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		c = strings.TrimSpace(c)
		if p, err := netip.ParsePrefix(c); err == nil {
			nets = append(nets, p.Masked())
			continue
		}
		a, err := netip.ParseAddr(c)
		if err != nil {
			panic("router: TrustedProxies: " + c + " is not a CIDR or IP address")
		}
		nets = append(nets, netip.PrefixFrom(a, a.BitLen()))
	}
	trusted := func(a netip.Addr) bool {
		a = a.Unmap()
		for _, p := range nets {
			if p.Contains(a) {
				return true
			}
		}
		return false
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			peer, err := netip.ParseAddr(host)
			if err != nil || !trusted(peer) {
				next.ServeHTTP(w, r)
				return
			}
			var chain []string
			for _, v := range r.Header.Values("X-Forwarded-For") {
				for _, p := range strings.Split(v, ",") {
					if p = strings.TrimSpace(p); p != "" {
						chain = append(chain, p)
					}
				}
			}
			client := ""
			for i := len(chain) - 1; i >= 0; i-- {
				a, err := netip.ParseAddr(chain[i])
				if err != nil {
					client = ""
					break
				}
				client = a.Unmap().String()
				if !trusted(a) {
					break
				}
			}
			if client == "" {
				next.ServeHTTP(w, r)
				return
			}
			r2 := new(http.Request)
			*r2 = *r
			r2.RemoteAddr = net.JoinHostPort(client, "0")
			next.ServeHTTP(w, r2)
		})
	}
}
