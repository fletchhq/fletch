//go:build cgo

package vips_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
	"github.com/fletchhq/fletch/images/vips"
)

const testMaxBytes = 1 << 20

func newProc(t *testing.T, opts ...vips.Option) images.Processor {
	t.Helper()
	p, err := vips.New(opts...)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// stdlibFormats limits a processor to what image.DecodeConfig can read back,
// which is what the conformance suite checks outputs with.
type stdlibFormats struct{ images.Processor }

func (s stdlibFormats) Formats() []images.Format {
	return slices.DeleteFunc(s.Processor.Formats(), func(f images.Format) bool { return f != images.JPEG && f != images.PNG })
}

func TestConformance(t *testing.T) {
	proc := stdlibFormats{newProc(t, vips.WithMaxBytes(testMaxBytes))}
	imagestest.Run(t, imagestest.Suite{
		Processor: proc,
		MaxBytes:  testMaxBytes,
		NewService: func(t *testing.T, f imagestest.Fixture) images.Service {
			opts := []images.Option{
				images.WithPresets(f.Presets...),
				images.WithProcessor(f.Processor),
				images.WithVariants(images.DiskVariants(filepath.Join(t.TempDir(), "variants"))),
				images.WithSource(images.KindStatic, images.StaticSource(f.Static)),
			}
			if f.Stored != nil {
				opts = append(opts, images.WithSource(images.KindStored, images.StorageSource(f.Stored)))
			}
			if f.Authorizer != nil {
				opts = append(opts, images.WithAuthorizer(f.Authorizer))
			}
			if f.SigningKey != nil {
				opts = append(opts, images.WithSignedTransforms(f.SigningKey))
			}
			return images.New(opts...)
		},
	})
}

func TestDescribeAndFormats(t *testing.T) {
	p := newProc(t)
	if !strings.HasPrefix(p.Name(), "images.vips@") || !strings.Contains(p.Name(), "+libvips") {
		t.Errorf("Name() = %q", p.Name())
	}
	d := p.Describe()
	for _, f := range []images.Format{images.JPEG, images.PNG, images.WebP} {
		if !slices.Contains(d.Encodes, f) {
			t.Errorf("Encodes %v lacks %s", d.Encodes, f)
		}
	}
	for _, f := range []images.Format{images.JPEG, images.PNG, images.GIF, images.WebP} {
		if !slices.Contains(d.Decodes, f) {
			t.Errorf("Decodes %v lacks %s", d.Decodes, f)
		}
	}
	t.Logf("%s encodes %v, decodes %v", d.Name, d.Encodes, d.Decodes)
}

// WebP and AVIF outputs cannot be read by the standard library, so they are
// read back with the processor's own Probe.
func TestModernFormatsRoundTrip(t *testing.T) {
	ctx := context.Background()
	p := newProc(t)
	src := imagestest.Photo(t, "jpeg", 400, 300)
	for _, f := range p.Formats() {
		var out bytes.Buffer
		info, err := p.Process(ctx, bytes.NewReader(src), images.Op{Width: 120, Height: 120, Fit: images.Cover, Format: f, Quality: 60}, &out)
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		back, err := p.Probe(ctx, bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Errorf("%s: probing output: %v", f, err)
			continue
		}
		if back.Format != f || back.Width != 120 || back.Height != 120 || info.Size != int64(out.Len()) {
			t.Errorf("%s: wrote %+v, read back %+v", f, info, back)
		}
		if f == images.WebP || f == images.AVIF {
			sm, err := p.Process(ctx, bytes.NewReader(out.Bytes()), images.Op{Width: 30, Fit: images.Within, Format: images.PNG}, &bytes.Buffer{})
			if err != nil || sm.Width != 30 || sm.Height != 30 {
				t.Errorf("%s as a source: %+v, %v", f, sm, err)
			}
		}
	}
}

func TestJPEGFlattensOntoWhite(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 40, 40))
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := newProc(t).Process(context.Background(), &b, images.Op{Width: 20, Format: images.JPEG}, &out); err != nil {
		t.Fatal(err)
	}
	dec, err := jpeg.Decode(&out)
	if err != nil {
		t.Fatal(err)
	}
	r, g, bl, _ := color.RGBAModel.Convert(dec.At(10, 10)).RGBA()
	if r>>8 < 240 || g>>8 < 240 || bl>>8 < 240 {
		t.Errorf("transparent pixel became %d,%d,%d; want white", r>>8, g>>8, bl>>8)
	}
}

func TestLimits(t *testing.T) {
	ctx := context.Background()
	p := newProc(t, vips.WithMaxPixels(10_000))
	if _, err := p.Probe(ctx, bytes.NewReader(imagestest.Photo(t, "png", 200, 200))); !errors.Is(err, images.ErrTooLarge) {
		t.Errorf("original over MaxPixels: err = %v", err)
	}
	ok := imagestest.Photo(t, "png", 50, 50)
	if _, err := p.Process(ctx, bytes.NewReader(ok), images.Op{Width: 500, Height: 500, Fit: images.Contain, Format: images.PNG}, &bytes.Buffer{}); !errors.Is(err, images.ErrTooLarge) {
		t.Errorf("output over MaxPixels: err = %v", err)
	}
	for name, data := range map[string][]byte{"empty": nil, "garbage": []byte("definitely not an image"), "svg": []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"/>`)} {
		if _, err := p.Probe(ctx, bytes.NewReader(data)); !errors.Is(err, images.ErrUnsupported) {
			t.Errorf("%s: err = %v, want ErrUnsupported", name, err)
		}
	}
}

func TestProcessUsesOpLimits(t *testing.T) {
	ctx := context.Background()
	p := newProc(t)
	src := imagestest.Photo(t, "png", 100, 100)
	run := func(op images.Op) error {
		op.Format = images.PNG
		_, err := p.Process(ctx, bytes.NewReader(src), op, &bytes.Buffer{})
		return err
	}
	if err := run(images.Op{MaxBytes: int64(len(src)) - 1}); !errors.Is(err, images.ErrTooLarge) {
		t.Errorf("input over op.MaxBytes: err = %v", err)
	}
	if err := run(images.Op{MaxPixels: 100*100 - 1}); !errors.Is(err, images.ErrTooLarge) {
		t.Errorf("input over op.MaxPixels: err = %v", err)
	}
	if err := run(images.Op{Width: 50, Height: 50, MaxPixels: 100 * 100}); err != nil {
		t.Errorf("within op limits: %v", err)
	}
	if err := run(images.Op{Width: 200, Height: 200, Fit: images.Contain, MaxPixels: 100*100 + 1}); !errors.Is(err, images.ErrTooLarge) {
		t.Errorf("output over op.MaxPixels: err = %v", err)
	}

	if err := run(images.Op{Width: 8, MaxBytes: math.MaxInt64}); err != nil {
		t.Errorf("op.MaxBytes = MaxInt64: %v", err)
	}
	huge := newProc(t, vips.WithMaxBytes(math.MaxInt64))
	if _, err := huge.Process(ctx, bytes.NewReader(imagestest.Photo(t, "png", 16, 16)), images.Op{Width: 8, Format: images.PNG}, &bytes.Buffer{}); err != nil {
		t.Errorf("WithMaxBytes(MaxInt64) on a 16x16 PNG: %v", err)
	}

	small := newProc(t, vips.WithMaxPixels(100), vips.WithMaxBytes(16))
	if err := func() error {
		_, err := small.Process(ctx, bytes.NewReader(src), images.Op{Format: images.PNG, MaxPixels: 100 * 100, MaxBytes: int64(len(src))}, &bytes.Buffer{})
		return err
	}(); err != nil {
		t.Errorf("op limits above the processor's should apply: %v", err)
	}
}
