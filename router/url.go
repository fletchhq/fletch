package router

import (
	"fmt"
	"net/url"
	"strings"
)

// URL builds the path of a named route. pairs are alternating parameter names
// and values; values are path-escaped, a catch-all value one segment at a
// time. Every parameter of the pattern must be given, every pair must name
// one, and a value must match its parameter's constraint.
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
	for k := range values {
		known := false
		for _, s := range r.params {
			known = known || s.name == k
		}
		if !known {
			return "", fmt.Errorf("router: URL(%q): unknown parameter %q", name, k)
		}
	}

	pattern := r.info.Pattern
	var b strings.Builder
	for _, spec := range r.params {
		i := strings.IndexByte(pattern, '{')
		b.WriteString(pattern[:i])
		v, ok := values[spec.name]
		if !ok {
			return "", fmt.Errorf("router: URL(%q): missing parameter %q", name, spec.name)
		}
		if v == "" {
			return "", fmt.Errorf("router: URL(%q): empty value for parameter %q", name, spec.name)
		}
		if spec.re != nil && !spec.re.MatchString(v) {
			return "", fmt.Errorf("router: URL(%q): parameter %q value %q does not match %s", name, spec.name, v, spec.expr)
		}
		if spec.catchAll {
			segs := strings.Split(v, "/")
			for j, s := range segs {
				segs[j] = url.PathEscape(s)
			}
			b.WriteString(strings.Join(segs, "/"))
		} else {
			b.WriteString(url.PathEscape(v))
		}
		pattern = pattern[paramClose(pattern, i)+1:]
	}
	b.WriteString(pattern)
	return b.String(), nil
}
