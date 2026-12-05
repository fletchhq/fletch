package domains

import (
	"fmt"
	"net/netip"
	"strings"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// Normalize turns what a tenant typed into the host to store: it trims
// space, drops a pasted scheme, path, query, or fragment, converts to an
// A-label (IDNA lookup profile), lower-cases it, and strips one trailing
// dot. apex reports whether the host is its own eTLD+1.
//
// It rejects, with an error wrapping ErrInvalidHost: empty input, user
// info, ports, wildcards, IP literals, single-label names, and bare public
// suffixes such as "com" or "co.uk".
func Normalize(input string) (host string, apex bool, err error) {
	bad := func(why string) (string, bool, error) {
		return "", false, fmt.Errorf("%w: %q: %s", ErrInvalidHost, input, why)
	}
	s := strings.TrimSpace(input)
	if _, rest, ok := strings.Cut(s, "://"); ok {
		s = rest
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	switch {
	case s == "":
		return bad("empty")
	case strings.Contains(s, "@"):
		return bad("has user info")
	case strings.Contains(s, "*"):
		return bad("wildcards are not allowed")
	case strings.HasPrefix(s, "["):
		return bad("IP literals are not allowed")
	case strings.Contains(s, ":"):
		if _, err := netip.ParseAddr(s); err == nil {
			return bad("IP literals are not allowed")
		}
		return bad("ports are not allowed")
	}
	s = strings.TrimSuffix(s, ".")
	a, err := idna.Lookup.ToASCII(s)
	if err != nil {
		return bad(err.Error())
	}
	h, ok := strictHost(strings.ToLower(a))
	if !ok {
		return bad("not a DNS host name")
	}
	if isIPLike(h) {
		return bad("IP literals are not allowed")
	}
	if !strings.Contains(h, ".") {
		return bad("single-label names are not allowed")
	}
	etld1, err := publicsuffix.EffectiveTLDPlusOne(h)
	if err != nil {
		return bad("a public suffix cannot be claimed")
	}
	return h, h == etld1, nil
}

// IsUnderZone reports whether host is zone or a name under it, comparing
// case-insensitively and ignoring one trailing dot on either. Apps use it
// to refuse tenant claims on the platform's own zone.
func IsUnderZone(host, zone string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	zone = strings.ToLower(strings.TrimSuffix(zone, "."))
	if zone == "" {
		return false
	}
	return host == zone || strings.HasSuffix(host, "."+zone)
}

// requestHost normalizes a Host header: it strips a port, then applies
// strictHost. Bracketed IPv6 literals and IP-like names are rejected.
func requestHost(h string) (string, bool) {
	if strings.HasPrefix(h, "[") {
		return "", false
	}
	if i := strings.LastIndexByte(h, ':'); i >= 0 {
		port := h[i+1:]
		if port == "" || strings.Trim(port, "0123456789") != "" {
			return "", false
		}
		h = h[:i]
	}
	return askHost(h)
}

// askHost normalizes a bare host name with no port, rejecting IP literals.
func askHost(h string) (string, bool) {
	h, ok := strictHost(strings.TrimSuffix(lowerASCII(h), "."))
	if !ok || isIPLike(h) {
		return "", false
	}
	return h, true
}

// strictHost checks an already lower-cased host with no trailing dot: at
// most 253 bytes, labels of 1 to 63 bytes from [a-z0-9-], no label starting
// or ending with '-'. Non-ASCII is rejected; browsers send A-labels.
func strictHost(h string) (string, bool) {
	if h == "" || len(h) > 253 {
		return "", false
	}
	start := 0
	for i := 0; i <= len(h); i++ {
		if i < len(h) && h[i] != '.' {
			c := h[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "", false
			}
			continue
		}
		label := h[start:i]
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", false
		}
		start = i + 1
	}
	return h, true
}

// isIPLike reports whether h parses as an IP address or ends in an
// all-digit label, which no top-level domain is and which some resolvers
// read as a shorthand IPv4 address.
func isIPLike(h string) bool {
	if _, err := netip.ParseAddr(h); err == nil {
		return true
	}
	last := h[strings.LastIndexByte(h, '.')+1:]
	return last != "" && strings.Trim(last, "0123456789") == ""
}

func lowerASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			return strings.ToLower(s)
		}
	}
	return s
}
