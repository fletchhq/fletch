package router

import (
	"context"
	"net/http"
	"strconv"
	"strings"
)

// TenantResolver looks up a normalized, port-free host. On a match it must
// return a non-nil context derived from the request context, true and nil.
// The resolver owns zone and tenant eligibility checks and must be safe for
// concurrent requests.
type TenantResolver func(context.Context, string) (context.Context, bool, error)

// TenantHosts guards routes in a Host group using r.Host, not forwarded
// headers. It panics on a nil resolver or invalid exclusion. Exclusions match
// exact normalized hosts, regardless of port. Invalid authorities get 400;
// exclusions, IPs and misses get 404; errors and nil contexts on a match get
// 503. On success the request retains its authority, including any port.
// Host-agnostic routes reached by fallthrough do not run group middleware.
func TenantHosts(resolve TenantResolver, excluded ...string) func(http.Handler) http.Handler {
	if resolve == nil {
		panic("router: TenantHosts: nil resolver")
	}
	skip := make(map[string]bool, len(excluded))
	for _, raw := range excluded {
		host, ok := strictAuthority(raw)
		if !ok {
			panic("router: TenantHosts: invalid exclusion: " + raw)
		}
		skip[host] = true
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, ok := strictAuthority(r.Host)
			if !ok {
				http.Error(w, "invalid Host", http.StatusBadRequest)
				return
			}
			if skip[host] || isIPHost(host) {
				http.NotFound(w, r)
				return
			}
			ctx, found, err := resolve(r.Context(), host)
			switch {
			case err != nil || (found && ctx == nil):
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			case !found:
				http.NotFound(w, r)
			default:
				next.ServeHTTP(w, r.WithContext(ctx))
			}
		})
	}
}

// strictAuthority keeps splitHost's normalization but requires an explicit
// port to be in 1..65535. A bare IPv6 address can itself end in a colon.
func strictAuthority(raw string) (string, bool) {
	host, port, ok := splitHost(raw)
	if !ok {
		return "", false
	}
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", false
		}
	} else if strings.HasSuffix(raw, ":") && !strings.HasSuffix(raw, "::") {
		return "", false
	}
	return host, true
}
