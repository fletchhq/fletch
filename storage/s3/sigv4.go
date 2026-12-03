package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	algorithm   = "AWS4-HMAC-SHA256"
	timeFormat  = "20060102T150405Z"
	dateFormat  = "20060102"
	emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func signingKey(secret, date, region string) []byte {
	k := hmacSHA256([]byte("AWS4"+secret), date)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, "s3")
	return hmacSHA256(k, "aws4_request")
}

func escape(s string, keepSlash bool) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, escape(k, false)+"="+escape(v, false))
		}
	}
	return strings.Join(parts, "&")
}

func canonicalRequest(method, escapedPath string, q url.Values, headers http.Header, host string, signed []string, payloadHash string) string {
	var h strings.Builder
	for _, name := range signed {
		v := host
		if name != "host" {
			v = strings.TrimSpace(headers.Get(name))
		}
		h.WriteString(name + ":" + v + "\n")
	}
	return strings.Join([]string{method, escapedPath, canonicalQuery(q), h.String(), strings.Join(signed, ";"), payloadHash}, "\n")
}

func stringToSign(now time.Time, region, canonical string) string {
	scope := now.Format(dateFormat) + "/" + region + "/s3/aws4_request"
	return strings.Join([]string{algorithm, now.Format(timeFormat), scope, sha256Hex([]byte(canonical))}, "\n")
}

func signature(secret, region string, now time.Time, canonical string) string {
	return hex.EncodeToString(hmacSHA256(signingKey(secret, now.Format(dateFormat), region), stringToSign(now, region, canonical)))
}

func signedHeaderNames(h http.Header) []string {
	names := []string{"host"}
	for k := range h {
		l := strings.ToLower(k)
		if l == "content-type" || l == "content-md5" || strings.HasPrefix(l, "x-amz-") {
			names = append(names, l)
		}
	}
	sort.Strings(names)
	return names
}

func signRequest(req *http.Request, cred AWSCredentials, region string, payloadHash string, now time.Time) {
	now = now.UTC()
	req.Header.Set("X-Amz-Date", now.Format(timeFormat))
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if cred.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", cred.SessionToken)
	}
	signed := signedHeaderNames(req.Header)
	canonical := canonicalRequest(req.Method, req.URL.EscapedPath(), req.URL.Query(), req.Header, req.URL.Host, signed, payloadHash)
	sig := signature(cred.SecretAccessKey, region, now, canonical)
	req.Header.Set("Authorization", algorithm+" Credential="+cred.AccessKeyID+"/"+now.Format(dateFormat)+"/"+region+"/s3/aws4_request, SignedHeaders="+strings.Join(signed, ";")+", Signature="+sig)
}

// presign returns u signed for method. Headers named in signedHeaders must
// be sent by the client with exactly these values.
func presign(method string, u *url.URL, cred AWSCredentials, region string, ttlSeconds int, now time.Time, signedHeaders http.Header) string {
	now = now.UTC()
	q := u.Query()
	q.Set("X-Amz-Algorithm", algorithm)
	q.Set("X-Amz-Credential", cred.AccessKeyID+"/"+now.Format(dateFormat)+"/"+region+"/s3/aws4_request")
	q.Set("X-Amz-Date", now.Format(timeFormat))
	q.Set("X-Amz-Expires", itoa(ttlSeconds))
	if cred.SessionToken != "" {
		q.Set("X-Amz-Security-Token", cred.SessionToken)
	}
	names := []string{"host"}
	for k := range signedHeaders {
		names = append(names, strings.ToLower(k))
	}
	sort.Strings(names)
	q.Set("X-Amz-SignedHeaders", strings.Join(names, ";"))
	canonical := canonicalRequest(method, u.EscapedPath(), q, signedHeaders, u.Host, names, "UNSIGNED-PAYLOAD")
	q.Set("X-Amz-Signature", signature(cred.SecretAccessKey, region, now, canonical))
	out := *u
	out.RawQuery = canonicalQuery(q)
	return out.String()
}

func hmacHex(key []byte, data string) string { return hex.EncodeToString(hmacSHA256(key, data)) }
