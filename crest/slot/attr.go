package slot

import "strings"

// UnsafeURL replaces a dynamic URL attribute value whose scheme can run
// script. It navigates nowhere and loads nothing.
const UnsafeURL = "about:invalid#fletch-unsafe-url"

var urlAttrs = map[string]bool{
	"href": true, "src": true, "action": true, "formaction": true,
	"xlink:href": true, "poster": true, "cite": true, "data": true,
}

// SafeAttr returns the value to render for a dynamic attribute: false (the
// attribute is left out) for inline event handlers such as onclick and for
// iframe srcdoc, whose value is a document that runs its own scripts, and
// UnsafeURL for a URL attribute with a javascript:, vbscript:, or
// non-image data: URL. Other values pass through. The Live client runtime
// applies the same rules.
func SafeAttr(name string, v any) any {
	n := strings.ToLower(name)
	if len(n) > 2 && strings.HasPrefix(n, "on") || n == "srcdoc" {
		return false
	}
	if s, ok := v.(string); ok && urlAttrs[n] && !SafeURL(s) {
		return UnsafeURL
	}
	return v
}

// SafeURL reports whether u is safe in a URL attribute: relative, or with a
// scheme other than javascript: and vbscript:, or a data: URL of a raster
// image. It ignores what browsers ignore: leading spaces and control
// characters, and tabs and newlines anywhere.
func SafeURL(u string) bool {
	u = strings.TrimLeft(u, "\x00\x01\x02\x03\x04\x05\x06\x07\x08\x09\x0a\x0b\x0c\x0d\x0e\x0f\x10\x11\x12\x13\x14\x15\x16\x17\x18\x19\x1a\x1b\x1c\x1d\x1e\x1f\x20")
	u = strings.NewReplacer("\t", "", "\n", "", "\r", "").Replace(u)
	scheme, _, ok := strings.Cut(u, ":")
	if !ok || !isScheme(scheme) {
		return true
	}
	switch strings.ToLower(scheme) {
	case "javascript", "vbscript":
		return false
	case "data":
		l := strings.ToLower(u)
		return strings.HasPrefix(l, "data:image/") && !strings.HasPrefix(l, "data:image/svg")
	}
	return true
}

func isScheme(s string) bool {
	if s == "" || !isAlpha(s[0]) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !isAlpha(c) && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
			return false
		}
	}
	return true
}

func isAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }
