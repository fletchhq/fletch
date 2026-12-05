// Package images defines Fletch's image pipeline interfaces: references to
// originals, presets, a Processor and VariantStore behind a Service, and the
// self-description that `fletch ax inspect` reads. It depends on nothing
// outside the standard library.
package images

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
)

var (
	// ErrNotFound is returned by a VariantStore when a variant is not
	// stored, and by a Source when an original does not exist.
	ErrNotFound = errors.New("images: not found")
	// ErrTooLarge is returned when an original exceeds MaxBytes or MaxPixels.
	ErrTooLarge = errors.New("images: image too large")
	// ErrUnsupported is returned for a format the processor cannot decode
	// or encode.
	ErrUnsupported = errors.New("images: unsupported format")
)

// AuthError wraps what an Authorizer, or its absence, returned. Callers that
// recover from ErrNotFound must check for it first, so a denial is never
// treated as a missing image.
type AuthError struct{ Err error }

func (e *AuthError) Error() string { return e.Err.Error() }

func (e *AuthError) Unwrap() error { return e.Err }

// RefKind says where an original lives.
type RefKind string

const (
	// KindStatic is an image in the repo's assets/img directory.
	KindStatic RefKind = "static"
	// KindStored is an upload held by the storage subsystem.
	KindStored RefKind = "stored"
	// KindRemote is an https URL. Remote sources are off by default.
	KindRemote RefKind = "remote"
)

// Ref names an original image.
type Ref struct {
	kind RefKind
	key  string
}

// Static refers to a repo image by its path under assets/img.
func Static(path string) Ref { return Ref{KindStatic, path} }

// Stored refers to an upload by its storage key.
func Stored(key string) Ref { return Ref{KindStored, key} }

// Remote refers to an image by https URL.
func Remote(url string) Ref { return Ref{KindRemote, url} }

// Kind returns where the original lives.
func (r Ref) Kind() RefKind { return r.kind }

// Key returns the path, storage key, or URL.
func (r Ref) Key() string { return r.key }

// IsZero reports whether r is the zero Ref.
func (r Ref) IsZero() bool { return r == Ref{} }

// String returns "kind:key".
func (r Ref) String() string { return string(r.kind) + ":" + r.key }

// Fit says how an image fills the requested box.
type Fit string

const (
	// Cover fills the box and crops the overflow.
	Cover Fit = "cover"
	// Contain scales up or down to fit inside the box and never crops.
	Contain Fit = "contain"
	// Within scales down to fit inside the box and never crops or upscales.
	Within Fit = "within"
)

// Placeholder says what to show while an image loads.
type Placeholder string

const (
	// None shows nothing.
	None Placeholder = "none"
	// Blur shows a tiny blurred data: URI.
	Blur Placeholder = "blur"
)

// Format is an image encoding.
type Format string

// The image encodings.
const (
	JPEG Format = "jpeg"
	PNG  Format = "png"
	GIF  Format = "gif"
	WebP Format = "webp"
	AVIF Format = "avif"
)

// Aspect is a width to height ratio. The zero value means "keep the original".
type Aspect struct{ W, H int }

// Ratio returns the Aspect w:h.
func Ratio(w, h int) Aspect { return Aspect{w, h} }

// MarshalText renders the Aspect as "w:h".
func (a Aspect) MarshalText() ([]byte, error) {
	if a == (Aspect{}) {
		return nil, nil
	}
	return []byte(strconv.Itoa(a.W) + ":" + strconv.Itoa(a.H)), nil
}

// Preset is a named set of sizes and formats. A preset URL is valid only for
// its own widths and formats, which bounds the request space.
type Preset struct {
	Name        string      `json:"name"`
	Widths      []int       `json:"widths"`
	Aspect      Aspect      `json:"aspect,omitzero"`
	Fit         Fit         `json:"fit,omitempty"`
	Formats     []Format    `json:"formats,omitempty"`
	Placeholder Placeholder `json:"placeholder,omitempty"`
}

// Op is one parameterized transform.
type Op struct {
	Width, Height int
	Fit           Fit
	Format        Format
	Quality       int
	// MaxBytes and MaxPixels, when above zero, replace the Processor's own
	// limits for this call, so one Processor can serve uploads with
	// different limits. They are not part of the variant key.
	MaxBytes  int64
	MaxPixels int64
}

// Info describes an encoded image.
type Info struct {
	Format Format
	Width  int
	Height int
	Size   int64
}

// PlaceholderSpec asks a Processor for a placeholder data: URI.
type PlaceholderSpec struct {
	Kind Placeholder
	// Width is the placeholder's width in pixels.
	Width int
}

// VariantKey identifies one generated variant. It is the SHA-256 of the
// source content hash, the canonical op, and the processor name and version,
// so new content or a processor upgrade yields new keys and nothing is purged
// by hand.
type VariantKey [sha256.Size]byte

// NewVariantKey derives the key of a variant.
func NewVariantKey(sourceHash string, op Op, processor string) VariantKey {
	return sha256.Sum256([]byte(sourceHash + "\x00" + op.canonical() + "\x00" + processor))
}

// String returns the key in hex.
func (k VariantKey) String() string { return hex.EncodeToString(k[:]) }

func (o Op) canonical() string {
	return fmt.Sprintf("w=%d&h=%d&fit=%s&fmt=%s&q=%d", o.Width, o.Height, o.Fit, o.Format, o.Quality)
}

// Source opens original images by key. One Source serves one RefKind.
type Source interface {
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

// Processor decodes, transforms, and encodes images.
type Processor interface {
	// Name identifies the processor and its version, such as
	// "images.purego@0.1.0". It is part of every VariantKey.
	Name() string
	// Probe reads the format and size from the header only.
	Probe(ctx context.Context, r io.Reader) (Info, error)
	// Process applies op to the image in r and writes the result to w.
	Process(ctx context.Context, r io.Reader, op Op, w io.Writer) (Info, error)
	// Placeholder returns a tiny data: URI for the image in r.
	Placeholder(ctx context.Context, r io.Reader, spec PlaceholderSpec) (string, error)
	// Formats lists what the processor can encode, best first.
	Formats() []Format
	// Describe reports the processor for AX inspection.
	Describe() ProcessorDescription
}

// ProcessorDescription is what a Processor reports about itself.
type ProcessorDescription struct {
	Name      string   `json:"name"`
	Decodes   []Format `json:"decodes,omitempty"`
	Encodes   []Format `json:"encodes,omitempty"`
	MaxPixels int      `json:"max_pixels,omitempty"`
	MaxBytes  int64    `json:"max_bytes,omitempty"`
}

// Authorizer decides whether the current request may read a Stored
// original. The Service calls it before serving any variant of a Stored ref.
type Authorizer interface {
	Authorize(ctx context.Context, ref Ref) error
}

// AuthorizerFunc adapts a function to Authorizer.
type AuthorizerFunc func(ctx context.Context, ref Ref) error

// Authorize calls f.
func (f AuthorizerFunc) Authorize(ctx context.Context, ref Ref) error { return f(ctx, ref) }

// Picture is everything a template needs to render one image of a preset:
// a <source> per extra format, the fallback <img>, the intrinsic size, and
// the placeholder.
type Picture struct {
	// Sources are the better formats, best first, each for a <source>.
	Sources []PictureSource
	// Src and Srcset are the fallback format, for the <img>.
	Src    string
	Srcset string
	Type   string
	// Width and Height are the intrinsic size of the largest variant.
	Width, Height int
	// Placeholder is a data: URI (a tiny blurred URL from a hosted
	// service), or "" when the preset has none.
	Placeholder string
}

// PictureSource is one <source> of a Picture.
type PictureSource struct {
	Type   string
	Srcset string
}

// VariantStore holds generated variants.
type VariantStore interface {
	// Name describes the store for AX output, such as "disk:data/variants".
	Name() string
	// Get returns a stored variant, or ErrNotFound.
	Get(ctx context.Context, key VariantKey) (io.ReadCloser, Info, error)
	// Put stores a variant. It is idempotent: the same key always carries the
	// same bytes.
	Put(ctx context.Context, key VariantKey, r io.Reader, info Info) error
	// PublicURL returns a direct URL when the store has one, such as R2 or S3.
	PublicURL(ctx context.Context, key VariantKey) (string, bool)
}

// Description is what a Service reports about itself for `fletch ax inspect`.
type Description struct {
	Provider         string   `json:"provider"`
	Processor        string   `json:"processor,omitempty"`
	Store            string   `json:"store,omitempty"`
	Formats          []Format `json:"formats,omitempty"`
	Sources          []string `json:"sources,omitempty"`
	SignedTransforms bool     `json:"signed_transforms"`
	MaxPixels        int      `json:"max_pixels,omitempty"`
	Presets          []Preset `json:"presets,omitempty"`
}

// Service is the image API handlers and templates use.
type Service interface {
	// Picture returns the URLs, intrinsic size, and placeholder of ref
	// rendered through a preset.
	Picture(ctx context.Context, ref Ref, preset string) (Picture, error)
	// URL returns the signed URL of a parameterized transform of ref.
	URL(ctx context.Context, ref Ref, op Op) (string, error)
	// Handler serves /_fletch/img/*.
	Handler() http.Handler
	// Presets lists the configured presets.
	Presets() []Preset
	// Describe reports the provider for AX inspection.
	Describe() Description
}
