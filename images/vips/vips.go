// Package vips is an images.Processor backed by libvips. It needs cgo and
// libvips 8.13 or newer (pkg-config name "vips"; on Debian and Ubuntu, the
// libvips-dev package). Built without cgo, New returns ErrCGOUnavailable, so
// the rest of an app still builds with CGO_ENABLED=0.
//
//	proc, err := vips.New(vips.WithMaxPixels(50_000_000))
//	imgs := images.New(images.WithProcessor(proc))
package vips

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"math"

	"github.com/fletchhq/fletch/images"
)

// ErrCGOUnavailable is returned by New in a build without cgo.
var ErrCGOUnavailable = errors.New("vips: built without cgo; libvips needs CGO_ENABLED=1")

const (
	version          = "0.1.0"
	defaultMaxPixels = 40_000_000
	defaultMaxBytes  = 50 << 20
	defaultQuality   = 75
	placeholderWidth = 16
)

type config struct {
	maxPixels int
	maxBytes  int64
}

// Option configures New.
type Option func(*config)

// WithMaxPixels sets the largest width*height of an original or output.
// Values of zero or less keep the default of 40 million.
func WithMaxPixels(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxPixels = n
		}
	}
}

// WithMaxBytes sets the largest encoded original. Values of zero or less
// keep the default of 50 MiB.
func WithMaxBytes(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.maxBytes = n
		}
	}
}

func newConfig(opts []Option) config {
	c := config{maxPixels: defaultMaxPixels, maxBytes: defaultMaxBytes}
	for _, o := range opts {
		o(&c)
	}
	return c
}

// forOp applies op.MaxBytes and op.MaxPixels over the configured limits, as
// the pure-Go processor does.
func (c config) forOp(op images.Op) config {
	if op.MaxBytes > 0 {
		c.maxBytes = op.MaxBytes
	}
	if op.MaxPixels > 0 {
		c.maxPixels = int(min(op.MaxPixels, math.MaxInt))
	}
	return c
}

// readLimited reads all of r, or fails with images.ErrTooLarge past n bytes.
func readLimited(r io.Reader, n int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, min(n, math.MaxInt64-1)+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > n {
		return nil, images.ErrTooLarge
	}
	return data, nil
}

// checkStdlibHeader enforces the pixel limit from a pure-Go header read of
// JPEG, PNG, and GIF before libvips parses anything.
func checkStdlibHeader(data []byte, maxPixels int) error {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	if int64(cfg.Width)*int64(cfg.Height) > int64(maxPixels) {
		return fmt.Errorf("%w: %dx%d is over the %d pixel limit", images.ErrTooLarge, cfg.Width, cfg.Height, maxPixels)
	}
	return nil
}

// samplePNG is a tiny sRGB image for checking which encoders work.
func samplePNG() []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = uint8(i * 7)
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return b.Bytes()
}

// plan matches the pure-Go processor's sizing, so swapping processors keeps
// every variant's dimensions.
func plan(srcW, srcH int, op images.Op) (w, h int, cover bool) {
	bw, bh := float64(op.Width), float64(op.Height)
	sw, sh := float64(srcW), float64(srcH)
	switch {
	case op.Width <= 0 && op.Height <= 0:
		return srcW, srcH, false
	case op.Width <= 0:
		bw = math.Inf(1)
	case op.Height <= 0:
		bh = math.Inf(1)
	}
	if op.Fit == images.Cover && op.Width > 0 && op.Height > 0 {
		return op.Width, op.Height, true
	}
	scale := math.Min(bw/sw, bh/sh)
	if op.Fit != images.Contain {
		scale = math.Min(scale, 1)
	}
	return max(1, int(math.Round(sw*scale))), max(1, int(math.Round(sh*scale))), false
}

func defaultFormat(src images.Format) images.Format {
	if src == images.PNG || src == images.GIF {
		return images.PNG
	}
	return images.JPEG
}
