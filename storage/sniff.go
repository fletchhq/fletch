package storage

import (
	"mime"
	"net/http"
	"strings"
)

// sniffedImages are the image types http.DetectContentType recognizes, so
// an upload declaring one must carry its signature.
var sniffedImages = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true,
	"image/bmp": true, "image/x-icon": true, "image/avif": true,
}

func canonicalMediaType(t string) string {
	switch t {
	case "image/jpg", "image/pjpeg":
		return "image/jpeg"
	case "image/vnd.microsoft.icon":
		return "image/x-icon"
	}
	return t
}

func textualMediaType(t string) bool {
	switch t {
	case "application/json", "application/xml", "application/javascript", "application/x-ndjson", "application/yaml", "application/x-yaml":
		return true
	}
	return strings.HasPrefix(t, "text/") || strings.HasSuffix(t, "+json") || strings.HasSuffix(t, "+xml")
}

// ContentTypeMatches reports whether head, the first bytes of an object
// (512 are enough), is plausible for the declared media type. Parameters
// such as charset are ignored. HTML is only accepted as text/html, a
// recognizable image only as its own type, and a declared PNG, JPEG, GIF,
// WebP, BMP, ICO, or AVIF must carry that format's signature. Bytes the
// sniffer cannot classify are accepted for types it does not know.
func ContentTypeMatches(declared string, head []byte) bool {
	d, _, err := mime.ParseMediaType(declared)
	if err != nil {
		return false
	}
	d = canonicalMediaType(d)
	if d == "application/octet-stream" || len(head) == 0 {
		return true
	}
	if len(head) > 512 {
		head = head[:512]
	}
	s, _, _ := mime.ParseMediaType(http.DetectContentType(head))
	s = canonicalMediaType(s)
	switch {
	case s == d:
		return true
	case s == "text/html":
		return false
	case d == "image/svg+xml":
		return s == "text/xml" || s == "text/plain"
	case strings.HasPrefix(s, "image/"):
		return false
	case sniffedImages[d]:
		return false
	case strings.HasPrefix(d, "image/"):
		return s == "application/octet-stream"
	case textualMediaType(d):
		return s == "text/plain" || s == "text/xml"
	case s == "text/xml":
		return false
	}
	return true
}
