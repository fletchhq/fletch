package ses

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const (
	algorithm  = "AWS4-HMAC-SHA256"
	timeFormat = "20060102T150405Z"
	dateFormat = "20060102"
	service    = "ses"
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

// sign adds AWS Signature V4 headers to req, which must have a JSON body
// already set. X-Amz-Security-Token is signed whenever cred has a token.
func sign(req *http.Request, cred AWSCredentials, region string, body []byte, now time.Time) {
	now = now.UTC()
	req.Header.Set("X-Amz-Date", now.Format(timeFormat))
	if cred.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", cred.SessionToken)
	}
	signed := []string{"content-type", "host", "x-amz-date"}
	if cred.SessionToken != "" {
		signed = append(signed, "x-amz-security-token")
	}
	var hdr strings.Builder
	for _, n := range signed {
		v := req.Header.Get(n)
		if n == "host" {
			v = req.URL.Host
		}
		hdr.WriteString(n + ":" + strings.TrimSpace(v) + "\n")
	}
	list := strings.Join(signed, ";")
	canonical := strings.Join([]string{req.Method, req.URL.EscapedPath(), req.URL.RawQuery, hdr.String(), list, sha256Hex(body)}, "\n")
	scope := now.Format(dateFormat) + "/" + region + "/" + service + "/aws4_request"
	sts := strings.Join([]string{algorithm, now.Format(timeFormat), scope, sha256Hex([]byte(canonical))}, "\n")
	k := hmacSHA256([]byte("AWS4"+cred.SecretAccessKey), now.Format(dateFormat))
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	req.Header.Set("Authorization", algorithm+" Credential="+cred.AccessKeyID+"/"+scope+", SignedHeaders="+list+", Signature="+hex.EncodeToString(hmacSHA256(k, sts)))
}
