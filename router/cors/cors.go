// Package cors is Cross-Origin Resource Sharing middleware. It depends only
// on the standard library.
package cors

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Config selects who may call the API from a browser.
type Config struct {
	// AllowedOrigins are exact origins ("https://app.example.com"), the
	// wildcard "*", or a leading-label wildcard ("https://*.example.com"),
	// which matches subdomains at any depth but not the bare domain.
	AllowedOrigins []string
	// AllowOriginFunc, when set, decides in addition to AllowedOrigins.
	AllowOriginFunc func(origin string) bool
	// AllowedMethods answer a preflight. Default GET, HEAD, POST.
	AllowedMethods []string
	// AllowedHeaders answer a preflight. "*" allows whatever the request asks
	// for. Default: none beyond the CORS-safelisted ones.
	AllowedHeaders []string
	// ExposedHeaders are readable by the page's script.
	ExposedHeaders []string
	// AllowCredentials allows cookies and Authorization. It cannot be
	// combined with the "*" origin: New panics, since that would let any site
	// act as the user.
	AllowCredentials bool
	// MaxAge is how long a browser may cache a preflight answer.
	MaxAge time.Duration
}

type matcher struct {
	any    bool
	exact  map[string]bool
	suffix []struct{ scheme, host string }
	fn     func(string) bool
}

func newMatcher(cfg Config) *matcher {
	m := &matcher{exact: map[string]bool{}, fn: cfg.AllowOriginFunc}
	for _, o := range cfg.AllowedOrigins {
		o = strings.TrimRight(strings.TrimSpace(o), "/")
		switch {
		case o == "*":
			m.any = true
		case strings.Contains(o, "*."):
			scheme, host, ok := strings.Cut(o, "://")
			if !ok || !strings.HasPrefix(host, "*.") {
				panic("cors: bad wildcard origin " + o)
			}
			m.suffix = append(m.suffix, struct{ scheme, host string }{scheme, host[1:]})
		default:
			m.exact[strings.ToLower(o)] = true
		}
	}
	return m
}

func (m *matcher) allowed(origin string) bool {
	if m.any || m.exact[strings.ToLower(origin)] {
		return true
	}
	if len(m.suffix) > 0 {
		if u, err := url.Parse(origin); err == nil && u.Host != "" {
			host := strings.ToLower(u.Host)
			for _, s := range m.suffix {
				if u.Scheme == s.scheme && strings.HasSuffix(host, s.host) && len(host) > len(s.host) {
					return true
				}
			}
		}
	}
	return m.fn != nil && m.fn(origin)
}

// New returns CORS middleware. A request without an Origin header passes
// through. A preflight (OPTIONS with Access-Control-Request-Method) from an
// allowed origin is answered with 204 and not passed on; one from a
// disallowed origin or for a disallowed method or header is answered 403
// without CORS headers. Responses always carry Vary: Origin.
func New(cfg Config) func(http.Handler) http.Handler {
	m := newMatcher(cfg)
	if cfg.AllowCredentials && m.any {
		panic("cors: AllowCredentials cannot be combined with the * origin")
	}
	methods := cfg.AllowedMethods
	if len(methods) == 0 {
		methods = []string{http.MethodGet, http.MethodHead, http.MethodPost}
	}
	allowedMethod := map[string]bool{}
	for _, mth := range methods {
		allowedMethod[strings.ToUpper(mth)] = true
	}
	allowAllHeaders := false
	allowedHeader := map[string]bool{}
	for _, h := range cfg.AllowedHeaders {
		if h == "*" {
			allowAllHeaders = true
		}
		allowedHeader[strings.ToLower(h)] = true
	}
	methodList := strings.Join(methods, ", ")
	exposed := strings.Join(cfg.ExposedHeaders, ", ")
	var maxAge string
	if cfg.MaxAge > 0 {
		maxAge = strconv.Itoa(int(cfg.MaxAge / time.Second))
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h := w.Header()
			h.Add("Vary", "Origin")
			origin := r.Header.Get("Origin")
			if origin == "" {
				next.ServeHTTP(w, r)
				return
			}
			preflight := r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != ""
			if preflight {
				h.Add("Vary", "Access-Control-Request-Method")
				h.Add("Vary", "Access-Control-Request-Headers")
			}
			if !m.allowed(origin) {
				if preflight {
					http.Error(w, "origin not allowed", http.StatusForbidden)
					return
				}
				next.ServeHTTP(w, r)
				return
			}
			setOrigin := func() {
				if m.any {
					h.Set("Access-Control-Allow-Origin", "*")
				} else {
					h.Set("Access-Control-Allow-Origin", origin)
				}
				if cfg.AllowCredentials {
					h.Set("Access-Control-Allow-Credentials", "true")
				}
			}
			if !preflight {
				setOrigin()
				if exposed != "" {
					h.Set("Access-Control-Expose-Headers", exposed)
				}
				next.ServeHTTP(w, r)
				return
			}
			if !allowedMethod[strings.ToUpper(r.Header.Get("Access-Control-Request-Method"))] {
				http.Error(w, "method not allowed", http.StatusForbidden)
				return
			}
			var reqHeaders []string
			if v := r.Header.Get("Access-Control-Request-Headers"); v != "" {
				for _, name := range strings.Split(v, ",") {
					name = strings.TrimSpace(name)
					if name == "" {
						continue
					}
					if !allowAllHeaders && !allowedHeader[strings.ToLower(name)] {
						http.Error(w, "header not allowed", http.StatusForbidden)
						return
					}
					reqHeaders = append(reqHeaders, name)
				}
			}
			setOrigin()
			h.Set("Access-Control-Allow-Methods", methodList)
			if len(reqHeaders) > 0 {
				h.Set("Access-Control-Allow-Headers", strings.Join(reqHeaders, ", "))
			}
			if maxAge != "" {
				h.Set("Access-Control-Max-Age", maxAge)
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
}
