package images

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
)

type imgproxy struct {
	cfg       config
	endpoint  string
	key, salt []byte
}

// Imgproxy returns a Service whose variants an imgproxy server at endpoint
// makes. key and salt are the decoded bytes of IMGPROXY_KEY and
// IMGPROXY_SALT; URLs are signed with HMAC-SHA256 of salt and path. With an
// empty key or salt the URLs use imgproxy's unsigned form and URL returns
// ErrUnsigned. Originals are fetched by imgproxy from WithOriginURL bases and
// WithHostedRemote origins. It does no I/O.
func Imgproxy(endpoint string, key, salt []byte, opts ...Option) Service {
	cfg := newHosted(opts)
	p := &imgproxy{cfg: cfg, endpoint: strings.TrimRight(endpoint, "/"), key: slices.Clone(key), salt: slices.Clone(salt)}
	return &hosted{
		cfg:      cfg,
		name:     "images.imgproxy",
		store:    "imgproxy:" + redactedURL(p.endpoint),
		formats:  []Format{AVIF, WebP, JPEG, PNG},
		signed:   len(key) > 0 && len(salt) > 0,
		provider: p,
	}
}

func (p *imgproxy) source(ref Ref) (string, error) { return originSource(p.cfg, ref) }

func (p *imgproxy) url(src string, t transform) string {
	var opts []string
	if t.named != "" {
		opts = append(opts, "pr:"+t.named)
	}
	op := t.op
	kind, enlarge := "fit", "0"
	switch {
	case op.Fit == Cover && op.Width > 0 && op.Height > 0:
		kind, enlarge = "fill", "1"
	case op.Fit == Contain:
		enlarge = "1"
	}
	opts = append(opts, "rs:"+kind+":"+strconv.Itoa(op.Width)+":"+strconv.Itoa(op.Height)+":"+enlarge)
	if op.Quality > 0 {
		opts = append(opts, "q:"+strconv.Itoa(op.Quality))
	}
	if t.blur {
		opts = append(opts, "bl:2")
	}
	path := "/" + strings.Join(opts, "/") + "/" + base64.RawURLEncoding.EncodeToString([]byte(src))
	if op.Format != "" {
		path += "." + imgproxyExt(op.Format)
	}
	sig := "insecure"
	if len(p.key) > 0 && len(p.salt) > 0 {
		sig = imgproxySign(p.key, p.salt, path)
	}
	return p.endpoint + "/" + sig + path
}

func imgproxySign(key, salt []byte, path string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write(salt)
	mac.Write([]byte(path))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func imgproxyExt(f Format) string {
	if f == JPEG {
		return "jpg"
	}
	return string(f)
}
