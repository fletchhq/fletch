package images

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type hostedConfig struct {
	origins     map[RefKind]string
	named       map[string]string
	deliveryURL string
	expiry      time.Duration
	sha256      bool
	now         func() time.Time
	remote      []string
}

// WithOriginURL tells a hosted service where it fetches refs of kind from,
// such as "https://app.example.com/assets" for Static refs or
// "s3://uploads" for Stored refs with imgproxy. A ref's key is appended as
// path segments. The local service ignores it.
func WithOriginURL(kind RefKind, base string) Option {
	return func(c *config) {
		if c.hosted.origins == nil {
			c.hosted.origins = map[RefKind]string{}
		}
		c.hosted.origins[kind] = strings.TrimRight(base, "/")
	}
}

// WithNamedTransform maps a preset to a transform configured on the hosted
// service: an imgproxy preset, a Cloudinary named transformation, or a
// Cloudflare Images variant. "{width}" in name is replaced by each preset
// width, for providers whose named transforms have a fixed size. The local
// service ignores it.
func WithNamedTransform(preset, name string) Option {
	return func(c *config) {
		if c.hosted.named == nil {
			c.hosted.named = map[string]string{}
		}
		c.hosted.named[preset] = name
	}
}

// WithDeliveryURL replaces the delivery host of Cloudinary
// (https://res.cloudinary.com) or Cloudflare Images
// (https://imagedelivery.net), for a custom domain.
func WithDeliveryURL(base string) Option {
	return func(c *config) { c.hosted.deliveryURL = strings.TrimRight(base, "/") }
}

// WithURLExpiry sets how long Cloudflare Images signed URLs stay valid:
// at least d and under 2d, with the expiry rounded so the same URL is built
// for d at a time and pages stay cacheable. The default is 24 hours.
func WithURLExpiry(d time.Duration) Option {
	return func(c *config) { c.hosted.expiry = d }
}

// WithHostedRemote lets Imgproxy and Cloudinary serve Remote refs from the
// given https origins. The provider fetches the original itself, so the
// redirect, dial-time address, and size limits of WithRemote do not apply:
// configure the provider to refuse redirects, non-public addresses, and
// oversized originals before turning this on. WithRemote alone does not
// enable Remote refs on a hosted service, and Cloudflare Images never
// serves them.
func WithHostedRemote(origins ...string) Option {
	return func(c *config) { c.hosted.remote = append(c.hosted.remote, origins...) }
}

// WithSHA256Signatures signs Cloudinary URLs with SHA-256 instead of SHA-1,
// for accounts set to the SHA-256 signature algorithm.
func WithSHA256Signatures() Option { return func(c *config) { c.hosted.sha256 = true } }

// transform is what a provider renders into a URL.
type transform struct {
	op    Op
	named string
	blur  bool
}

type provider interface {
	// source resolves ref to what the provider loads: a URL, a public ID,
	// or an image ID.
	source(ref Ref) (string, error)
	url(src string, t transform) string
}

// hosted is a Service whose variants an external service makes. It only
// builds URLs: no Processor, VariantStore, or network call is involved.
type hosted struct {
	cfg      config
	name     string
	store    string
	formats  []Format
	signed   bool
	provider provider
}

func newHosted(opts []Option) config {
	cfg := config{maxPixels: defaultMaxPixels, sources: map[RefKind]Source{}}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.hosted.now == nil {
		cfg.hosted.now = time.Now
	}
	return cfg
}

func (h *hosted) Presets() []Preset { return clonePresets(h.cfg.presets) }

func (h *hosted) Handler() http.Handler { return http.NotFoundHandler() }

func (h *hosted) Describe() Description {
	var sources []string
	for _, k := range []RefKind{KindStatic, KindStored, KindRemote} {
		if _, err := h.provider.source(Ref{k, "x"}); !errors.Is(err, ErrNotFound) {
			sources = append(sources, string(k))
		}
	}
	return Description{
		Provider:         h.name,
		Store:            h.store,
		Formats:          slices.Clone(h.formats),
		Sources:          sources,
		SignedTransforms: h.signed,
		MaxPixels:        h.cfg.maxPixels,
		Presets:          h.Presets(),
	}
}

func (h *hosted) authorize(ctx context.Context, ref Ref) error {
	if ref.kind != KindStored {
		return nil
	}
	if h.cfg.authorizer == nil {
		return &AuthError{ErrNoAuthorizer}
	}
	if err := h.cfg.authorizer.Authorize(ctx, ref); err != nil {
		return &AuthError{err}
	}
	return nil
}

func (h *hosted) preset(name string) (Preset, bool) {
	for _, p := range h.cfg.presets {
		if p.Name == name {
			return p, true
		}
	}
	return Preset{}, false
}

// URL returns the provider URL of op. The provider serves it without asking
// the Authorizer, so a Stored ref is authorized here.
func (h *hosted) URL(ctx context.Context, ref Ref, op Op) (string, error) {
	if !h.signed {
		return "", ErrUnsigned
	}
	if ref.IsZero() {
		return "", errors.New("images: empty ref")
	}
	if err := checkOp(op, h.cfg.maxPixels); err != nil {
		return "", err
	}
	if op.Format != "" && !slices.Contains(h.formats, op.Format) {
		return "", fmt.Errorf("%w: %s cannot encode %q", ErrUnsupported, h.name, op.Format)
	}
	if err := h.authorize(ctx, ref); err != nil {
		return "", err
	}
	src, err := h.provider.source(ref)
	if err != nil {
		return "", err
	}
	return h.provider.url(src, transform{op: op}), nil
}

// Picture lists every preset width per format. The provider's formats that
// the preset names become <source> elements; a preset without formats, or
// a provider that negotiates on its own, gets one srcset with no type. The
// intrinsic size is the largest width and, when the preset sets an aspect,
// its height; the original's size is not fetched. A blur placeholder is a
// URL of a tiny blurred variant rather than a data: URI.
func (h *hosted) Picture(ctx context.Context, ref Ref, name string) (Picture, error) {
	p, ok := h.preset(name)
	if !ok {
		return Picture{}, fmt.Errorf("%w: %q", ErrUnknownPreset, name)
	}
	if err := h.authorize(ctx, ref); err != nil {
		return Picture{}, err
	}
	src, err := h.provider.source(ref)
	if err != nil {
		return Picture{}, err
	}
	var formats []Format
	for _, f := range p.Formats {
		if slices.Contains(h.formats, f) && !slices.Contains(formats, f) {
			formats = append(formats, f)
		}
	}
	if len(formats) == 0 {
		formats = []Format{""}
	}
	var vs []Variant
	widest := Variant{}
	for _, f := range formats {
		for _, w := range p.Widths {
			op := presetOp(p, w, f)
			v := Variant{PresetWidth: w, Op: op, Width: w, Height: op.Height}
			vs = append(vs, v)
			if w > widest.Width {
				widest = v
			}
		}
	}
	urlOf := func(v Variant) string {
		return h.provider.url(src, transform{op: v.Op, named: h.named(p.Name, v.PresetWidth)})
	}
	pic := pictureOf(vs, urlOf)
	pic.Width, pic.Height = widest.Width, widest.Height
	if p.Placeholder == Blur {
		pic.Placeholder = h.provider.url(src, transform{op: Op{Width: placeholderSize, Fit: Within, Quality: 30}, blur: true})
	}
	return pic, nil
}

func (h *hosted) named(preset string, width int) string {
	n := h.cfg.hosted.named[preset]
	return strings.ReplaceAll(n, "{width}", strconv.Itoa(width))
}

// originSource resolves Static and Stored refs through WithOriginURL and
// Remote refs through the WithHostedRemote allowlist, with no network access.
func originSource(cfg config, ref Ref) (string, error) {
	if ref.kind == KindRemote {
		if len(cfg.hosted.remote) == 0 {
			return "", fmt.Errorf("%w: hosted services do not fetch remote refs through WithRemote; use WithHostedRemote", ErrNotFound)
		}
		rs := &remoteSource{origins: httpsOrigins(cfg.hosted.remote)}
		u, err := url.Parse(ref.key)
		if err != nil {
			return "", fmt.Errorf("%w: %v", ErrForbiddenOrigin, err)
		}
		if err := rs.check(u); err != nil {
			return "", err
		}
		return u.String(), nil
	}
	base, ok := cfg.hosted.origins[ref.kind]
	if !ok {
		return "", fmt.Errorf("%w: no origin for %s refs; use WithOriginURL", ErrNotFound, ref.kind)
	}
	key, err := cleanKey(ref.key)
	if err != nil {
		return "", err
	}
	return base + "/" + escapeSegments(key), nil
}

func httpsOrigins(origins []string) []string {
	var out []string
	for _, o := range origins {
		if u, err := url.Parse(strings.TrimSpace(o)); err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil {
			out = append(out, originOf(u))
		}
	}
	return out
}

// cleanKey refuses keys that would climb out of the origin base.
func cleanKey(key string) (string, error) {
	key = strings.TrimLeft(key, "/")
	if key == "" {
		return "", fmt.Errorf("%w: empty key", ErrNotFound)
	}
	if strings.ContainsRune(key, '\\') {
		return "", fmt.Errorf("%w: invalid key %q", ErrNotFound, key)
	}
	for seg := range strings.SplitSeq(key, "/") {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("%w: invalid key %q", ErrNotFound, key)
		}
	}
	return key, nil
}

func escapeSegments(key string) string {
	segs := strings.Split(key, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

// redactedURL drops userinfo and the query from a configured endpoint.
func redactedURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "[invalid]"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
