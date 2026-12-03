package config

import (
	"regexp"
	"slices"
	"strings"
)

var sensitiveWords = []string{
	"password", "passwd", "secret", "token", "apikey", "privatekey", "accesskey",
	"clientsecret", "signingkey", "masterkey", "webhooksecret", "dsn", "credential",
}

// IsSensitiveName reports whether a config key, struct field, or
// environment variable name suggests a secret, ignoring case, "_", "-" and
// ".". A name holding a word such as password, secret, token, apikey, or
// dsn is sensitive, and so is one whose last segment is "key" (APP_KEY,
// stripe.key). Load, Inspect, and fletch config env-example share it.
func IsSensitiveName(name string) bool {
	n := foldKey(strings.ReplaceAll(name, ".", ""))
	if slices.ContainsFunc(sensitiveWords, func(w string) bool { return strings.Contains(n, w) }) {
		return true
	}
	segs := strings.FieldsFunc(name, func(r rune) bool { return r == '_' || r == '-' || r == '.' })
	return len(segs) > 0 && strings.EqualFold(segs[len(segs)-1], "key")
}

// isSensitivePath: any segment of a dotted path is a sensitive name.
func isSensitivePath(p string) bool {
	return slices.ContainsFunc(strings.Split(p, "."), func(seg string) bool {
		if i := strings.IndexByte(seg, '['); i >= 0 {
			seg = seg[:i]
		}
		return IsSensitiveName(seg)
	})
}

// urlPasswordRE finds the password in the userinfo of a URL, such as a
// database DSN, wherever it sits in a value. The password part allows "/"
// so an unescaped one is still caught; masking too much is the safe side.
var urlPasswordRE = regexp.MustCompile(`(://[^/?#\s:@"']*:)([^\s@"']+)(@)`)

const urlPasswordMask = "xxxxx"

// HasURLPassword reports whether s holds a URL with a password, such as
// postgres://user:pass@host/db.
func HasURLPassword(s string) bool {
	for _, m := range urlPasswordRE.FindAllStringSubmatch(s, -1) {
		if m[2] != urlPasswordMask {
			return true
		}
	}
	return false
}

// RedactURLPassword replaces the password of every URL in s with "xxxxx",
// as URL.Redacted does. changed is false when s held no URL password.
func RedactURLPassword(s string) (out string, changed bool) {
	if !HasURLPassword(s) {
		return s, false
	}
	return urlPasswordRE.ReplaceAllString(s, "${1}"+urlPasswordMask+"${3}"), true
}

func redactURLs(s string) string {
	out, _ := RedactURLPassword(s)
	return out
}
