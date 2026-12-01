package images

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
)

const defaultMaxPixels = 40_000_000

// ErrUnsigned is returned by URL when no signing key was configured.
var ErrUnsigned = errors.New("images: signed transforms are not enabled; use WithSignedTransforms")

type config struct {
	presets   []Preset
	maxPixels int
	signKey   []byte
}

// Option configures New.
type Option func(*config)

// WithPresets adds presets to the service.
func WithPresets(presets ...Preset) Option {
	return func(c *config) { c.presets = append(c.presets, clonePresets(presets)...) }
}

// WithMaxPixels sets the largest output, in pixels, that URL will sign.
// Values of zero or less keep the default of 40 million.
func WithMaxPixels(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxPixels = n
		}
	}
}

// WithSignedTransforms enables URL by signing each transform with an
// HMAC-SHA256 of key, so a client cannot mint new sizes.
func WithSignedTransforms(key []byte) Option {
	return func(c *config) { c.signKey = slices.Clone(key) }
}

type local struct {
	cfg config
}

// New returns the default local Service. In Phase 0 it carries configuration,
// signs transform URLs, and describes itself so `fletch ax inspect` works end
// to end; the pure-Go processor and disk variant store arrive in v0.1.
func New(opts ...Option) Service {
	cfg := config{maxPixels: defaultMaxPixels}
	for _, o := range opts {
		o(&cfg)
	}
	return &local{cfg: cfg}
}

func (s *local) Presets() []Preset { return clonePresets(s.cfg.presets) }

func (s *local) Describe() Description {
	return Description{
		Provider:         "images.local",
		Processor:        "images.purego@0.1.0",
		Store:            "disk:data/variants",
		Formats:          []Format{JPEG, PNG},
		Sources:          []string{string(KindStatic), string(KindStored)},
		SignedTransforms: len(s.cfg.signKey) > 0,
		MaxPixels:        s.cfg.maxPixels,
		Presets:          s.Presets(),
	}
}

func (s *local) URL(_ context.Context, ref Ref, op Op) (string, error) {
	if len(s.cfg.signKey) == 0 {
		return "", ErrUnsigned
	}
	if ref.IsZero() {
		return "", errors.New("images: empty ref")
	}
	if op.Width < 0 || op.Height < 0 || (op.Width == 0 && op.Height == 0) {
		return "", fmt.Errorf("images: op needs a positive width or height, got %dx%d", op.Width, op.Height)
	}
	if op.Quality < 0 || op.Quality > 100 {
		return "", fmt.Errorf("images: quality %d out of range 0-100", op.Quality)
	}
	if op.Width > 0 && op.Height > 0 && op.Width*op.Height > s.cfg.maxPixels {
		return "", fmt.Errorf("images: %dx%d exceeds the %d pixel limit", op.Width, op.Height, s.cfg.maxPixels)
	}
	base := "/_fletch/img/" + string(ref.kind) + "/" + url.PathEscape(ref.key)
	query := op.canonical()
	mac := hmac.New(sha256.New, s.cfg.signKey)
	mac.Write([]byte(ref.String() + "?" + query))
	return base + "?" + query + "&sig=" + hex.EncodeToString(mac.Sum(nil)), nil
}

func clonePresets(in []Preset) []Preset {
	if in == nil {
		return nil
	}
	out := make([]Preset, len(in))
	for i, p := range in {
		p.Widths = slices.Clone(p.Widths)
		p.Formats = slices.Clone(p.Formats)
		out[i] = p
	}
	return out
}
