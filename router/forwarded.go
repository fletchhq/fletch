package router

import (
	"context"
	"net/http"
	"strings"
)

// PrivateRanges lists loopback, RFC 1918 and IPv6 unique-local networks, a
// convenient trusted-peer set for a proxy on the same host or private network.
var PrivateRanges = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"127.0.0.0/8",
	"::1/128",
	"fc00::/7",
}

type forwardedConfig struct {
	proto, host, strictHost bool
}

// ForwardedOption selects which forwarded headers ForwardedHeaders and
// WithForwarded honor.
type ForwardedOption func(*forwardedConfig)

// WithForwardedProto trusts X-Forwarded-Proto: it sets r.URL.Scheme and the
// value TrustedProto reports.
func WithForwardedProto() ForwardedOption {
	return func(c *forwardedConfig) { c.proto = true }
}

// WithForwardedHost trusts X-Forwarded-Host and rewrites r.Host from it. It
// is off by default because proxies such as Caddy preserve Host.
func WithForwardedHost() ForwardedOption {
	return func(c *forwardedConfig) { c.host = true }
}

// WithStrictForwardedHost enables host forwarding and rejects a trusted
// peer's X-Forwarded-Host with 400 unless it is a single valid authority
// with no port or a port in 1..65535. An absent header or an untrusted
// peer leaves r.Host unchanged. Use only with proxies that replace the
// header, and apply before any middleware that rewrites RemoteAddr.
func WithStrictForwardedHost() ForwardedOption {
	return func(c *forwardedConfig) { c.host, c.strictHost = true, true }
}

type trustedProtoKey struct{}

// TrustedProto returns the request scheme, "http" or "https", that a trusted
// proxy reported through X-Forwarded-Proto. ok is false when the header was
// absent, invalid, or sent by an untrusted peer, so callers such as HSTS must
// not fall back to the raw header.
func TrustedProto(r *http.Request) (string, bool) {
	v, ok := r.Context().Value(trustedProtoKey{}).(string)
	return v, ok
}

// forwarded returns the function that applies the headers to a request, or
// r unchanged. It returns false to reject a request.
func forwarded(fn string, cidrs []string, opts []ForwardedOption) func(*http.Request) (*http.Request, bool) {
	var cfg forwardedConfig
	for _, o := range opts {
		o(&cfg)
	}
	trusted := parseTrusted(fn, cidrs)
	return func(r *http.Request) (*http.Request, bool) {
		if !cfg.proto && !cfg.host {
			return r, true
		}
		peer, ok := peerAddr(r)
		if !ok || !trusted(peer) {
			return r, true
		}
		var proto, host string
		if cfg.proto {
			proto = forwardedProto(r)
		}
		if cfg.strictHost {
			values := r.Header.Values("X-Forwarded-Host")
			if len(values) > 1 {
				return nil, false
			}
			if len(values) == 1 {
				host = values[0]
				if _, ok := strictAuthority(host); !ok {
					return nil, false
				}
			}
		} else if cfg.host {
			host = forwardedHost(r)
		}
		if proto == "" && host == "" {
			return r, true
		}
		r2 := new(http.Request)
		*r2 = *r
		if proto != "" {
			u := *r.URL
			u.Scheme = proto
			r2.URL = &u
			r2.TLS = r.TLS
			r2 = r2.WithContext(context.WithValue(r.Context(), trustedProtoKey{}, proto))
		}
		if host != "" {
			r2.Host = host
		}
		return r2, true
	}
}

// lastValue returns the rightmost non-empty token across all lines of a
// comma-separated header: the value appended by the proxy closest to this
// server. Tokens to its left may be client-supplied and are never trusted.
func lastValue(r *http.Request, name string) string {
	v := r.Header.Values(name)
	for i := len(v) - 1; i >= 0; i-- {
		parts := strings.Split(v[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			if t := strings.TrimSpace(parts[j]); t != "" {
				return t
			}
		}
	}
	return ""
}

func forwardedProto(r *http.Request) string {
	switch p := strings.ToLower(lastValue(r, "X-Forwarded-Proto")); p {
	case "http", "https":
		return p
	}
	return ""
}

func forwardedHost(r *http.Request) string {
	h := lastValue(r, "X-Forwarded-Host")
	if h == "" {
		return ""
	}
	if _, ok := NormalizeHost(h); !ok {
		return ""
	}
	return h
}

// ForwardedHeaders returns middleware that applies X-Forwarded-Proto and
// X-Forwarded-Host, as enabled by opts, but only when the connection's peer
// is inside one of cidrs (CIDR prefixes or single IPs, as TrustedProxies
// takes them). With no option it changes nothing. By default, the rightmost
// non-empty value of a repeated or comma-separated header wins, ignoring
// client-injected prefixes. Schemes other than http or https and hosts
// rejected by NormalizeHost are ignored. WithStrictForwardedHost instead
// rejects ambiguous or invalid host headers. ForwardedHeaders panics on an invalid cidr.
//
// Router.Host groups match before middleware runs; to rewrite the host
// first, use WithForwarded.
func ForwardedHeaders(cidrs []string, opts ...ForwardedOption) func(http.Handler) http.Handler {
	apply := forwarded("ForwardedHeaders", cidrs, opts)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			r, ok := apply(r)
			if !ok {
				http.Error(w, "invalid X-Forwarded-Host", http.StatusBadRequest)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// WithForwarded applies ForwardedHeaders inside ServeHTTP before host
// matching, so both host forwarding options affect Host groups.
// ServeFast defers to ServeHTTP on a router that has it.
func WithForwarded(cidrs []string, opts ...ForwardedOption) Option {
	apply := forwarded("WithForwarded", cidrs, opts)
	var cfg forwardedConfig
	for _, o := range opts {
		o(&cfg)
	}
	info := ForwardedInfo{Enabled: true, Proto: cfg.proto, Host: cfg.host, Trusted: append([]string{}, cidrs...)}
	return func(s *state) {
		s.forwarded = apply
		s.forwardedInfo = info
	}
}
