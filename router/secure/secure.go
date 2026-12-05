// Package secure sets browser security headers: HSTS, nosniff, framing and
// referrer policy, a permissions policy, and a Content-Security-Policy with a
// fresh cryptographic nonce per request. It depends only on the standard
// library.
package secure

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/router"
)

// NonceSource is a CSP source value that New replaces with 'nonce-<value>'
// for the current request, for example script-src 'self' {nonce}.
const NonceSource = "{nonce}"

type nonceKey struct{}

// Nonce returns the CSP nonce for the request in ctx, or "" when the secure
// middleware did not run. Put it in the nonce attribute of inline scripts and
// styles.
func Nonce(ctx context.Context) string {
	n, _ := ctx.Value(nonceKey{}).(string)
	return n
}

// Config selects the headers. A zero field omits its header.
type Config struct {
	// HSTSMaxAge enables Strict-Transport-Security on HTTPS requests.
	HSTSMaxAge         time.Duration
	HSTSSubdomains     bool
	HSTSPreload        bool
	ContentTypeNoSniff bool
	// FrameOptions is "DENY" or "SAMEORIGIN". It also sets the CSP
	// frame-ancestors directive when CSP does not.
	FrameOptions      string
	ReferrerPolicy    string
	PermissionsPolicy string
	// CSP maps a directive to its sources, for example
	// "script-src": {"'self'", secure.NonceSource}. Directives are written in
	// sorted order.
	CSP map[string][]string
	// CSPReportOnly sends Content-Security-Policy-Report-Only instead.
	CSPReportOnly bool
}

// Default is a strict starting point: two-year HSTS with subdomains, nosniff,
// DENY framing, a strict-origin-when-cross-origin referrer policy, a locked
// permissions policy, and a CSP that allows same-origin resources plus
// nonce'd inline scripts and styles.
func Default() Config {
	return Config{
		HSTSMaxAge:         2 * 365 * 24 * time.Hour,
		HSTSSubdomains:     true,
		ContentTypeNoSniff: true,
		FrameOptions:       "DENY",
		ReferrerPolicy:     "strict-origin-when-cross-origin",
		PermissionsPolicy:  "camera=(), microphone=(), geolocation=()",
		CSP: map[string][]string{
			"default-src":     {"'self'"},
			"script-src":      {"'self'", NonceSource},
			"style-src":       {"'self'", NonceSource},
			"img-src":         {"'self'", "data:"},
			"object-src":      {"'none'"},
			"base-uri":        {"'self'"},
			"form-action":     {"'self'"},
			"frame-ancestors": {"'none'"},
		},
	}
}

func newNonce() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("secure: no randomness: " + err.Error())
	}
	return base64.RawStdEncoding.EncodeToString(b[:])
}

func (c Config) policy(nonce string) string {
	csp := c.CSP
	if len(csp) == 0 {
		return ""
	}
	if _, has := csp["frame-ancestors"]; !has {
		switch strings.ToUpper(c.FrameOptions) {
		case "DENY":
			csp = withDirective(csp, "frame-ancestors", "'none'")
		case "SAMEORIGIN":
			csp = withDirective(csp, "frame-ancestors", "'self'")
		}
	}
	names := make([]string, 0, len(csp))
	for k := range csp {
		names = append(names, k)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, k := range names {
		srcs := make([]string, len(csp[k]))
		for i, s := range csp[k] {
			if s == NonceSource {
				s = "'nonce-" + nonce + "'"
			}
			srcs[i] = s
		}
		parts = append(parts, strings.TrimSpace(k+" "+strings.Join(srcs, " ")))
	}
	return strings.Join(parts, "; ")
}

func withDirective(m map[string][]string, k string, v ...string) map[string][]string {
	out := make(map[string][]string, len(m)+1)
	for a, b := range m {
		out[a] = b
	}
	out[k] = v
	return out
}

func (c Config) hsts() string {
	if c.HSTSMaxAge <= 0 {
		return ""
	}
	v := "max-age=" + strconv.FormatInt(int64(c.HSTSMaxAge/time.Second), 10)
	if c.HSTSSubdomains {
		v += "; includeSubDomains"
	}
	if c.HSTSPreload {
		v += "; preload"
	}
	return v
}

// New returns middleware that sets the headers on every response and stores a
// per-request nonce in the request context. HSTS is sent only for requests
// that arrived over TLS or that a trusted proxy marked https (see
// router.ForwardedHeaders and router.WithForwarded), because browsers ignore
// it on plain HTTP. A raw X-Forwarded-Proto header is never believed.
func New(cfg Config) func(http.Handler) http.Handler {
	hsts := cfg.hsts()
	cspHeader := "Content-Security-Policy"
	if cfg.CSPReportOnly {
		cspHeader += "-Report-Only"
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			nonce := newNonce()
			h := w.Header()
			if hsts != "" && (r.TLS != nil || trustedHTTPS(r)) {
				h.Set("Strict-Transport-Security", hsts)
			}
			if cfg.ContentTypeNoSniff {
				h.Set("X-Content-Type-Options", "nosniff")
			}
			if cfg.FrameOptions != "" {
				h.Set("X-Frame-Options", strings.ToUpper(cfg.FrameOptions))
			}
			if cfg.ReferrerPolicy != "" {
				h.Set("Referrer-Policy", cfg.ReferrerPolicy)
			}
			if cfg.PermissionsPolicy != "" {
				h.Set("Permissions-Policy", cfg.PermissionsPolicy)
			}
			if p := cfg.policy(nonce); p != "" {
				h.Set(cspHeader, p)
			}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), nonceKey{}, nonce)))
		})
	}
}

func trustedHTTPS(r *http.Request) bool {
	p, ok := router.TrustedProto(r)
	return ok && p == "https"
}
