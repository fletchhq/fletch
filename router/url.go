package router

import (
	"fmt"
	"net/url"
	"strings"
)

// URL builds the path of a named route. pairs are alternating parameter names
// and values; values are path-escaped. Every parameter of the pattern must be
// given, and every pair must name one.
func (rt *Router) URL(name string, pairs ...string) (string, error) {
	r, ok := rt.st.names[name]
	if !ok {
		return "", fmt.Errorf("router: unknown route name %q", name)
	}
	if len(pairs)%2 != 0 {
		return "", fmt.Errorf("router: URL(%q): odd number of name/value arguments", name)
	}
	values := make(map[string]string, len(pairs)/2)
	for i := 0; i < len(pairs); i += 2 {
		values[pairs[i]] = pairs[i+1]
	}

	pattern := r.info.Pattern
	var b strings.Builder
	used := 0
	for len(pattern) > 0 {
		i := strings.IndexByte(pattern, '{')
		if i < 0 {
			b.WriteString(pattern)
			break
		}
		b.WriteString(pattern[:i])
		end := strings.IndexByte(pattern, '}')
		key := pattern[i+1 : end]
		v, ok := values[key]
		if !ok {
			return "", fmt.Errorf("router: URL(%q): missing parameter %q", name, key)
		}
		if v == "" {
			return "", fmt.Errorf("router: URL(%q): empty value for parameter %q", name, key)
		}
		b.WriteString(url.PathEscape(v))
		used++
		pattern = pattern[end+1:]
	}
	if used != len(values) {
		for k := range values {
			if !strings.Contains(r.info.Pattern, "{"+k+"}") {
				return "", fmt.Errorf("router: URL(%q): unknown parameter %q", name, k)
			}
		}
	}
	return b.String(), nil
}
