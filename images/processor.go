package images

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math"
)

const (
	processorName   = "images.purego@0.1.0"
	defaultMaxBytes = 50 << 20
	defaultQuality  = 75
	placeholderSize = 16
)

// Limits bound what a Processor accepts before it decodes anything.
type Limits struct {
	// MaxPixels is the largest width*height of an original. Zero means
	// 40 million.
	MaxPixels int
	// MaxBytes is the largest encoded original. Zero means 50 MiB.
	MaxBytes int64
}

func (l Limits) withDefaults() Limits {
	if l.MaxPixels <= 0 {
		l.MaxPixels = defaultMaxPixels
	}
	if l.MaxBytes <= 0 {
		l.MaxBytes = defaultMaxBytes
	}
	return l
}

type pureGo struct {
	limits Limits
}

// NewProcessor returns the default pure-Go Processor. It decodes JPEG, PNG,
// GIF, and WebP, applies a JPEG's EXIF orientation, and encodes JPEG and PNG.
func NewProcessor(limits Limits) Processor {
	return &pureGo{limits: limits.withDefaults()}
}

func (p *pureGo) Name() string { return processorName }

func (p *pureGo) Formats() []Format { return []Format{JPEG, PNG} }

func (p *pureGo) Describe() ProcessorDescription {
	return ProcessorDescription{
		Name:      processorName,
		Decodes:   []Format{JPEG, PNG, GIF, WebP},
		Encodes:   p.Formats(),
		MaxPixels: p.limits.MaxPixels,
		MaxBytes:  p.limits.MaxBytes,
	}
}

// limitedReader fails with ErrTooLarge once more than n bytes are read, so a
// header that never ends cannot make Probe read an unbounded stream.
type limitedReader struct {
	r io.Reader
	n int64
}

func (l *limitedReader) Read(b []byte) (int, error) {
	if l.n < 0 {
		return 0, fmt.Errorf("%w: over the byte limit", ErrTooLarge)
	}
	if int64(len(b)) > l.n+1 {
		b = b[:l.n+1]
	}
	n, err := l.r.Read(b)
	l.n -= int64(n)
	if l.n < 0 {
		return n, fmt.Errorf("%w: over the byte limit", ErrTooLarge)
	}
	return n, err
}

func (p *pureGo) Probe(ctx context.Context, r io.Reader) (Info, error) {
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	return p.probe(&limitedReader{r: r, n: p.limits.MaxBytes}, p.limits)
}

// exifWindow is how much of a JPEG's start probe reads ahead to find its
// EXIF orientation.
const exifWindow = 128 << 10

func (p *pureGo) probe(src io.Reader, lim Limits) (Info, error) {
	r := bufio.NewReaderSize(src, exifWindow)
	orientation := 1
	if head, _ := r.Peek(exifWindow); len(head) > 2 && head[0] == 0xFF && head[1] == 0xD8 {
		orientation = jpegOrientation(head)
	}
	cfg, name, err := image.DecodeConfig(r)
	if err != nil {
		if errors.Is(err, ErrTooLarge) {
			return Info{}, err
		}
		if errors.Is(err, image.ErrFormat) {
			return Info{}, fmt.Errorf("%w: %v", ErrUnsupported, err)
		}
		return Info{}, fmt.Errorf("images: reading header: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return Info{}, fmt.Errorf("images: header declares %dx%d", cfg.Width, cfg.Height)
	}
	if int64(cfg.Width)*int64(cfg.Height) > int64(lim.MaxPixels) {
		return Info{}, fmt.Errorf("%w: %dx%d is over the %d pixel limit", ErrTooLarge, cfg.Width, cfg.Height, lim.MaxPixels)
	}
	if orientation >= 5 {
		cfg.Width, cfg.Height = cfg.Height, cfg.Width
	}
	return Info{Format: Format(name), Width: cfg.Width, Height: cfg.Height}, nil
}

// decode reads the whole original, probes its header, and only then decodes.
func (p *pureGo) decode(ctx context.Context, r io.Reader, lim Limits) (image.Image, Info, error) {
	if err := ctx.Err(); err != nil {
		return nil, Info{}, err
	}
	data, err := io.ReadAll(&limitedReader{r: r, n: lim.MaxBytes})
	if err != nil {
		return nil, Info{}, err
	}
	info, err := p.probe(bytes.NewReader(data), lim)
	if err != nil {
		return nil, Info{}, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, Info{}, fmt.Errorf("images: decoding %s: %w", info.Format, err)
	}
	if info.Format == JPEG {
		img = orient(img, jpegOrientation(data))
	}
	// A GIF's first frame can be smaller than, or offset inside, the logical
	// screen that probe reads, so all later work uses the decoded bounds.
	b := img.Bounds()
	if b.Empty() {
		return nil, Info{}, fmt.Errorf("images: decoded %s is empty", info.Format)
	}
	if int64(b.Dx())*int64(b.Dy()) > int64(lim.MaxPixels) {
		return nil, Info{}, fmt.Errorf("%w: decoded %dx%d is over the %d pixel limit", ErrTooLarge, b.Dx(), b.Dy(), lim.MaxPixels)
	}
	info.Width, info.Height = b.Dx(), b.Dy()
	info.Size = int64(len(data))
	return img, info, nil
}

func (p *pureGo) Process(ctx context.Context, r io.Reader, op Op, w io.Writer) (Info, error) {
	lim := p.limitsFor(op)
	src, in, err := p.decode(ctx, r, lim)
	if err != nil {
		return Info{}, err
	}
	format := op.Format
	if format == "" {
		format = defaultFormat(in.Format)
	}
	if format != JPEG && format != PNG {
		return Info{}, fmt.Errorf("%w: cannot encode %q", ErrUnsupported, format)
	}
	dw, dh, crop := plan(in.Width, in.Height, op)
	if int64(dw)*int64(dh) > int64(lim.MaxPixels) {
		return Info{}, fmt.Errorf("%w: output %dx%d is over the %d pixel limit", ErrTooLarge, dw, dh, lim.MaxPixels)
	}
	crop = crop.Add(src.Bounds().Min)
	out := resample(ctx, src, crop, dw, dh)
	if err := ctx.Err(); err != nil {
		return Info{}, err
	}
	cw := &countingWriter{w: w}
	if err := encode(cw, out, format, op.Quality); err != nil {
		return Info{}, err
	}
	return Info{Format: format, Width: dw, Height: dh, Size: cw.n}, nil
}

func (p *pureGo) limitsFor(op Op) Limits {
	lim := p.limits
	if op.MaxBytes > 0 {
		lim.MaxBytes = op.MaxBytes
	}
	if op.MaxPixels > 0 {
		lim.MaxPixels = int(min(op.MaxPixels, math.MaxInt))
	}
	return lim
}

func (p *pureGo) Placeholder(ctx context.Context, r io.Reader, spec PlaceholderSpec) (string, error) {
	if spec.Kind == None || spec.Kind == "" {
		return "", nil
	}
	if spec.Kind != Blur {
		return "", fmt.Errorf("images: unknown placeholder %q", spec.Kind)
	}
	src, in, err := p.decode(ctx, r, p.limits)
	if err != nil {
		return "", err
	}
	width := spec.Width
	if width <= 0 {
		width = placeholderSize
	}
	dw, dh, crop := plan(in.Width, in.Height, Op{Width: width, Fit: Within})
	small := resample(ctx, src, crop.Add(src.Bounds().Min), dw, dh)
	blurred := boxBlur(boxBlur(small))
	var b bytes.Buffer
	if err := encode(&b, blurred, JPEG, 40); err != nil {
		return "", err
	}
	return "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(b.Bytes()), nil
}

// defaultFormat keeps PNG for PNG and GIF originals, which may carry
// transparency, and uses JPEG for the rest.
func defaultFormat(src Format) Format {
	if src == PNG || src == GIF {
		return PNG
	}
	return JPEG
}

// plan returns the output size of op applied to a srcW x srcH original,
// and the source rectangle to read. Only Cover crops.
func plan(srcW, srcH int, op Op) (w, h int, crop image.Rectangle) {
	crop = image.Rect(0, 0, srcW, srcH)
	bw, bh := float64(op.Width), float64(op.Height)
	sw, sh := float64(srcW), float64(srcH)
	switch {
	case op.Width <= 0 && op.Height <= 0:
		return srcW, srcH, crop
	case op.Width <= 0:
		bw = math.Inf(1)
	case op.Height <= 0:
		bh = math.Inf(1)
	}
	if op.Fit == Cover && op.Width > 0 && op.Height > 0 {
		scale := math.Max(bw/sw, bh/sh)
		cw := min(srcW, max(1, int(math.Round(bw/scale))))
		ch := min(srcH, max(1, int(math.Round(bh/scale))))
		x0, y0 := (srcW-cw)/2, (srcH-ch)/2
		return op.Width, op.Height, image.Rect(x0, y0, x0+cw, y0+ch)
	}
	scale := math.Min(bw/sw, bh/sh)
	if op.Fit != Contain {
		scale = math.Min(scale, 1)
	}
	return max(1, int(math.Round(sw*scale))), max(1, int(math.Round(sh*scale))), crop
}

// resample scales the crop of src to dw x dh by area averaging in
// premultiplied RGBA, one output row at a time so memory stays O(width).
func resample(ctx context.Context, src image.Image, crop image.Rectangle, dw, dh int) *image.RGBA {
	rgba := toRGBA(src)
	sw, sh := crop.Dx(), crop.Dy()
	out := image.NewRGBA(image.Rect(0, 0, dw, dh))
	xw := weights(sw, dw)
	yw := weights(sh, dh)
	row := make([]float64, sw*4)
	for y := range dh {
		if y%64 == 0 && ctx.Err() != nil {
			return out
		}
		clear(row)
		for _, t := range yw[y] {
			off := rgba.PixOffset(crop.Min.X, crop.Min.Y+t.i)
			pix := rgba.Pix[off : off+sw*4]
			for i, v := range pix {
				row[i] += float64(v) * t.w
			}
		}
		dst := out.Pix[y*out.Stride : y*out.Stride+dw*4]
		for x := range dw {
			var acc [4]float64
			for _, t := range xw[x] {
				s := row[t.i*4 : t.i*4+4]
				acc[0] += s[0] * t.w
				acc[1] += s[1] * t.w
				acc[2] += s[2] * t.w
				acc[3] += s[3] * t.w
			}
			for c := range 4 {
				dst[x*4+c] = clamp8(acc[c])
			}
		}
	}
	return out
}

func toRGBA(src image.Image) *image.RGBA {
	if rgba, ok := src.(*image.RGBA); ok {
		return rgba
	}
	rgba := image.NewRGBA(src.Bounds())
	draw.Draw(rgba, rgba.Bounds(), src, src.Bounds().Min, draw.Src)
	return rgba
}

type tap struct {
	i int
	w float64
}

// weights maps each of dn output pixels to the n input pixels it covers,
// weighted by coverage. When upscaling each output reads one input.
func weights(n, dn int) [][]tap {
	out := make([][]tap, dn)
	scale := float64(n) / float64(dn)
	for d := range dn {
		lo, hi := float64(d)*scale, float64(d+1)*scale
		if scale <= 1 {
			out[d] = []tap{{min(n-1, int((lo+hi)/2)), 1}}
			continue
		}
		var taps []tap
		for i := int(lo); i < n && float64(i) < hi; i++ {
			cover := math.Min(hi, float64(i+1)) - math.Max(lo, float64(i))
			if cover > 0 {
				taps = append(taps, tap{i, cover / scale})
			}
		}
		out[d] = taps
	}
	return out
}

func clamp8(v float64) uint8 {
	switch {
	case v <= 0:
		return 0
	case v >= 255:
		return 255
	}
	return uint8(v + 0.5)
}

// boxBlur is a 3x3 mean filter with clamped edges.
func boxBlur(src *image.RGBA) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(b)
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			var acc [4]int
			for dy := -1; dy <= 1; dy++ {
				for dx := -1; dx <= 1; dx++ {
					px := min(max(x+dx, b.Min.X), b.Max.X-1)
					py := min(max(y+dy, b.Min.Y), b.Max.Y-1)
					o := src.PixOffset(px, py)
					for c := range 4 {
						acc[c] += int(src.Pix[o+c])
					}
				}
			}
			o := out.PixOffset(x, y)
			for c := range 4 {
				out.Pix[o+c] = uint8(acc[c] / 9)
			}
		}
	}
	return out
}

func encode(w io.Writer, img *image.RGBA, format Format, quality int) error {
	switch format {
	case PNG:
		return png.Encode(w, img)
	case JPEG:
		if quality <= 0 {
			quality = defaultQuality
		}
		return jpeg.Encode(w, onWhite(img), &jpeg.Options{Quality: min(quality, 100)})
	}
	return fmt.Errorf("%w: cannot encode %q", ErrUnsupported, format)
}

// onWhite flattens transparency, which JPEG cannot carry, onto white.
func onWhite(img *image.RGBA) image.Image {
	opaque := true
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 0xff {
			opaque = false
			break
		}
	}
	if opaque {
		return img
	}
	out := image.NewRGBA(img.Bounds())
	draw.Draw(out, out.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.Draw(out, out.Bounds(), img, img.Bounds().Min, draw.Over)
	return out
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}
