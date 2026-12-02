package images

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type cloudinary struct {
	cfg       config
	base      string
	cloudName string
	secret    []byte
}

// Cloudinary returns a Service whose variants Cloudinary makes for the
// cloud cloudName. Stored refs are public IDs of uploads to the cloud, unless
// WithOriginURL(KindStored, ...) is set; Static refs and Remote refs are
// fetched from their WithOriginURL base and WithHostedRemote origins. With an API
// secret, URLs carry Cloudinary's signed-delivery component (SHA-1, or
// SHA-256 with WithSHA256Signatures); without one, URL returns ErrUnsigned.
// It does no I/O.
func Cloudinary(cloudName string, apiSecret []byte, opts ...Option) Service {
	cfg := newHosted(opts)
	base := cfg.hosted.deliveryURL
	if base == "" {
		base = "https://res.cloudinary.com"
	}
	p := &cloudinary{cfg: cfg, base: base, cloudName: cloudName, secret: slices.Clone(apiSecret)}
	return &hosted{
		cfg:      cfg,
		name:     "images.cloudinary",
		store:    "cloudinary:" + redactedURL(base) + "/" + cloudName,
		formats:  []Format{AVIF, WebP, JPEG, PNG},
		signed:   len(apiSecret) > 0,
		provider: p,
	}
}

// source returns "upload/<public id>" or "fetch/<url>".
func (p *cloudinary) source(ref Ref) (string, error) {
	if ref.kind == KindStored && p.cfg.hosted.origins[KindStored] == "" {
		key, err := cleanKey(ref.key)
		if err != nil {
			return "", err
		}
		return "upload/" + key, nil
	}
	u, err := originSource(p.cfg, ref)
	if err != nil {
		return "", err
	}
	return "fetch/" + u, nil
}

func (p *cloudinary) url(src string, t transform) string {
	delivery, id, _ := strings.Cut(src, "/")
	op := t.op
	params := []string{"c_" + cloudinaryCrop(op), "f_auto", "q_auto"}
	if op.Format != "" {
		params[1] = "f_" + cloudinaryFormat(op.Format)
	}
	if op.Quality > 0 {
		params[2] = "q_" + strconv.Itoa(op.Quality)
	}
	if t.blur {
		params = append(params, "e_blur:1000")
	}
	if op.Width > 0 {
		params = append(params, "w_"+strconv.Itoa(op.Width))
	}
	if op.Height > 0 {
		params = append(params, "h_"+strconv.Itoa(op.Height))
	}
	if t.named != "" {
		params = append(params, "t_"+t.named)
	}
	slices.Sort(params)
	tr := strings.Join(params, ",")
	out := p.base + "/" + p.cloudName + "/image/" + delivery + "/"
	if len(p.secret) > 0 {
		out += p.signature(tr+"/"+id) + "/"
	}
	return out + tr + "/" + cloudinaryEscape(id)
}

func (p *cloudinary) signature(toSign string) string {
	var sum []byte
	if p.cfg.hosted.sha256 {
		s := sha256.Sum256([]byte(toSign + string(p.secret)))
		sum = s[:]
	} else {
		s := sha1.Sum([]byte(toSign + string(p.secret)))
		sum = s[:]
	}
	return "s--" + base64.URLEncoding.EncodeToString(sum)[:8] + "--"
}

func cloudinaryCrop(op Op) string {
	switch {
	case op.Fit == Cover && op.Width > 0 && op.Height > 0:
		return "fill"
	case op.Fit == Contain:
		return "fit"
	}
	return "limit"
}

func cloudinaryFormat(f Format) string {
	if f == JPEG {
		return "jpg"
	}
	return string(f)
}

// cloudinaryEscape percent-encodes what Cloudinary's SDKs do: everything but
// letters, digits, and "_.-/:".
func cloudinaryEscape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("_.-/:", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
