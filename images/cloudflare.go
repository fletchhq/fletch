package images

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

const defaultURLExpiry = 24 * time.Hour

type cloudflareImages struct {
	cfg         config
	base        string
	accountHash string
	key         []byte
}

// CloudflareImages returns a Service whose variants Cloudflare Images makes
// for the account with accountHash. Static and Stored keys are Cloudflare
// image IDs (custom IDs may contain "/"); Remote refs are not supported.
// Presets map to flexible variants, or to named variants with
// WithNamedTransform. Cloudflare picks AVIF, WebP, or the original format
// from the browser's Accept header, so pictures carry one srcset. With a
// signing key, URLs carry an HMAC-SHA256 "sig" and an "exp" (see
// WithURLExpiry); without one, URL returns ErrUnsigned. It does no I/O.
func CloudflareImages(accountHash string, signingKey []byte, opts ...Option) Service {
	cfg := newHosted(opts)
	base := cfg.hosted.deliveryURL
	if base == "" {
		base = "https://imagedelivery.net"
	}
	p := &cloudflareImages{cfg: cfg, base: base, accountHash: accountHash, key: slices.Clone(signingKey)}
	return &hosted{
		cfg:      cfg,
		name:     "images.cloudflare",
		store:    "cloudflare-images:" + redactedURL(base) + "/" + accountHash,
		signed:   len(signingKey) > 0,
		provider: p,
	}
}

func (p *cloudflareImages) source(ref Ref) (string, error) {
	if ref.kind != KindStatic && ref.kind != KindStored {
		return "", fmt.Errorf("%w: Cloudflare Images serves only uploaded image IDs, not %s refs", ErrNotFound, ref.kind)
	}
	return cleanKey(ref.key)
}

func (p *cloudflareImages) url(id string, t transform) string {
	variant := t.named
	if variant == "" {
		op := t.op
		var params []string
		if op.Width > 0 {
			params = append(params, "w="+strconv.Itoa(op.Width))
		}
		if op.Height > 0 {
			params = append(params, "h="+strconv.Itoa(op.Height))
		}
		params = append(params, "fit="+cloudflareFit(op))
		if op.Quality > 0 {
			params = append(params, "q="+strconv.Itoa(op.Quality))
		}
		if t.blur {
			params = append(params, "blur=50")
		}
		variant = strings.Join(params, ",")
	}
	path := "/" + p.accountHash + "/" + escapeSegments(id) + "/" + variant
	if len(p.key) == 0 {
		return p.base + path
	}
	query := "exp=" + strconv.FormatInt(cloudflareExpiry(p.cfg.hosted.now(), p.cfg.hosted.expiry), 10)
	mac := hmac.New(sha256.New, p.key)
	mac.Write([]byte(path + "?" + query))
	return p.base + path + "?" + query + "&sig=" + hex.EncodeToString(mac.Sum(nil))
}

// cloudflareExpiry rounds the expiry to a window of ttl, so a URL stays the
// same, and cacheable, for ttl while remaining valid for at least ttl.
func cloudflareExpiry(now time.Time, ttl time.Duration) int64 {
	if ttl < time.Second {
		ttl = defaultURLExpiry
	}
	window := int64(ttl / time.Second)
	return (now.Unix()/window + 2) * window
}

func cloudflareFit(op Op) string {
	switch {
	case op.Fit == Cover && op.Width > 0 && op.Height > 0:
		return "cover"
	case op.Fit == Contain:
		return "contain"
	}
	return "scale-down"
}
