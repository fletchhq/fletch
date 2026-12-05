package images

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"math"
	"math/rand"
	"strings"
	"testing"
)

var quadrants = [4]color.RGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 0, 255}}

// quadrantJPEG is 32x16: red, green on top, blue, yellow below, so every
// orientation puts a different color in each corner.
func quadrantJPEG(t testing.TB) []byte {
	t.Helper()
	m := image.NewRGBA(image.Rect(0, 0, 32, 16))
	for y := range 16 {
		for x := range 32 {
			m.SetRGBA(x, y, quadrants[(y/8)*2+x/16])
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 100}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func exifSegment(o binary.AppendByteOrder, orientation uint16) []byte {
	tiff := []byte("II*\x00")
	if o == binary.AppendByteOrder(binary.BigEndian) {
		tiff = []byte("MM\x00*")
	}
	tiff = o.AppendUint32(tiff, 8)
	tiff = o.AppendUint16(tiff, 1)
	tiff = o.AppendUint16(tiff, tagOrientation)
	tiff = o.AppendUint16(tiff, 3)
	tiff = o.AppendUint32(tiff, 1)
	tiff = o.AppendUint16(tiff, orientation)
	tiff = append(tiff, 0, 0)
	tiff = o.AppendUint32(tiff, 0)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	seg := binary.BigEndian.AppendUint16([]byte{0xFF, 0xE1}, uint16(len(payload)+2))
	return append(seg, payload...)
}

func withEXIF(jpg, seg []byte) []byte {
	out := append([]byte{}, jpg[:2]...)
	out = append(out, seg...)
	return append(out, jpg[2:]...)
}

func near(a, b color.RGBA) bool {
	d := func(x, y uint8) int { return max(int(x)-int(y), int(y)-int(x)) }
	return d(a.R, b.R) < 60 && d(a.G, b.G) < 60 && d(a.B, b.B) < 60
}

func pngOf(t *testing.T, data []byte, op Op) image.Image {
	t.Helper()
	var out bytes.Buffer
	op.Format = PNG
	if _, err := NewProcessor(Limits{}).Process(context.Background(), bytes.NewReader(data), op, &out); err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(&out)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func corners(img image.Image) [4]color.RGBA {
	b := img.Bounds()
	at := func(x, y int) color.RGBA { return color.RGBAModel.Convert(img.At(x, y)).(color.RGBA) }
	return [4]color.RGBA{at(b.Min.X+1, b.Min.Y+1), at(b.Max.X-2, b.Min.Y+1), at(b.Min.X+1, b.Max.Y-2), at(b.Max.X-2, b.Max.Y-2)}
}

func TestEXIFOrientationRotatesPixels(t *testing.T) {
	base := quadrantJPEG(t)
	R, G, B, Y := quadrants[0], quadrants[1], quadrants[2], quadrants[3]
	cases := []struct {
		orientation uint16
		w, h        int
		want        [4]color.RGBA
	}{
		{1, 32, 16, [4]color.RGBA{R, G, B, Y}},
		{2, 32, 16, [4]color.RGBA{G, R, Y, B}},
		{3, 32, 16, [4]color.RGBA{Y, B, G, R}},
		{4, 32, 16, [4]color.RGBA{B, Y, R, G}},
		{5, 16, 32, [4]color.RGBA{R, B, G, Y}},
		{6, 16, 32, [4]color.RGBA{B, R, Y, G}},
		{7, 16, 32, [4]color.RGBA{Y, G, B, R}},
		{8, 16, 32, [4]color.RGBA{G, Y, R, B}},
	}
	for _, order := range []binary.AppendByteOrder{binary.LittleEndian, binary.BigEndian} {
		for _, c := range cases {
			t.Run(fmt.Sprintf("%T/%d", order, c.orientation), func(t *testing.T) {
				data := withEXIF(base, exifSegment(order, c.orientation))
				img := pngOf(t, data, Op{})
				if b := img.Bounds(); b.Dx() != c.w || b.Dy() != c.h {
					t.Fatalf("size = %dx%d, want %dx%d", b.Dx(), b.Dy(), c.w, c.h)
				}
				for i, got := range corners(img) {
					if !near(got, c.want[i]) {
						t.Errorf("corner %d = %v, want %v", i, got, c.want[i])
					}
				}
				info, err := NewProcessor(Limits{}).Probe(context.Background(), bytes.NewReader(data))
				if err != nil || info.Width != c.w || info.Height != c.h {
					t.Errorf("Probe = %+v, %v; want %dx%d", info, err, c.w, c.h)
				}
			})
		}
	}
}

func TestEXIFOrientationAppliesBeforeResizeAndCrop(t *testing.T) {
	data := withEXIF(quadrantJPEG(t), exifSegment(binary.LittleEndian, 6))
	img := pngOf(t, data, Op{Width: 16, Height: 16, Fit: Cover})
	if b := img.Bounds(); b.Dx() != 16 || b.Dy() != 16 {
		t.Fatalf("size = %v", b)
	}
	c := corners(img)
	if !near(c[0], quadrants[2]) || !near(c[1], quadrants[0]) {
		t.Errorf("cover crop of rotated image has corners %v", c)
	}
}

func TestMalformedEXIFNeverPanics(t *testing.T) {
	base := quadrantJPEG(t)
	good := exifSegment(binary.LittleEndian, 6)
	p := NewProcessor(Limits{})
	for n := 0; n <= len(good); n++ {
		data := withEXIF(base, good[:n])
		jpegOrientation(data)
		if n == len(good) {
			continue
		}
		_, _ = p.Probe(context.Background(), bytes.NewReader(data))
		_, _ = p.Process(context.Background(), bytes.NewReader(data), Op{Width: 8, Format: PNG}, io.Discard)
	}
	rng := rand.New(rand.NewSource(1))
	for range 2000 {
		seg := bytes.Clone(good)
		for range 1 + rng.Intn(4) {
			seg[rng.Intn(len(seg))] = byte(rng.Intn(256))
		}
		jpegOrientation(withEXIF(base, seg))
	}
	if got := jpegOrientation(withEXIF(base, exifSegment(binary.LittleEndian, 9))); got != 1 {
		t.Errorf("orientation 9 = %d, want 1", got)
	}
	bad := bytes.Clone(good)
	binary.LittleEndian.PutUint32(bad[4+6+4:], 0xFFFFFFF0)
	data := withEXIF(base, bad)
	img := pngOf(t, data, Op{})
	if b := img.Bounds(); b.Dx() != 32 || b.Dy() != 16 {
		t.Errorf("malformed EXIF changed the image to %v", b)
	}
}

func FuzzJPEGOrientation(f *testing.F) {
	f.Add(withEXIF(quadrantJPEG(f), exifSegment(binary.LittleEndian, 6)))
	f.Add(withEXIF(quadrantJPEG(f), exifSegment(binary.BigEndian, 8)))
	f.Add([]byte{0xFF, 0xD8, 0xFF, 0xE1, 0x00, 0x02})
	f.Fuzz(func(t *testing.T, data []byte) {
		if o := jpegOrientation(data); o < 1 || o > 8 {
			t.Fatalf("orientation %d", o)
		}
	})
}

// A 1x1 lossless WebP.
const tinyWebP = "UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA=="

func TestWebPDecodes(t *testing.T) {
	data, err := base64.StdEncoding.DecodeString(tinyWebP)
	if err != nil {
		t.Fatal(err)
	}
	p := NewProcessor(Limits{})
	info, err := p.Probe(context.Background(), bytes.NewReader(data))
	if err != nil || info.Format != WebP || info.Width != 1 || info.Height != 1 {
		t.Fatalf("Probe = %+v, %v", info, err)
	}
	var out bytes.Buffer
	got, err := p.Process(context.Background(), bytes.NewReader(data), Op{Width: 1, Format: PNG}, &out)
	if err != nil || got.Format != PNG {
		t.Fatalf("Process = %+v, %v", got, err)
	}
	if !contains(p.Describe().Decodes, WebP) {
		t.Errorf("Describe().Decodes = %v, want WebP", p.Describe().Decodes)
	}
}

func contains(fs []Format, f Format) bool {
	for _, x := range fs {
		if x == f {
			return true
		}
	}
	return false
}

func TestOpLimitsOverrideTheProcessor(t *testing.T) {
	data := quadrantJPEG(t)
	ctx := context.Background()
	strict := NewProcessor(Limits{})
	if _, err := strict.Process(ctx, bytes.NewReader(data), Op{Width: 8, Format: PNG, MaxBytes: 100}, io.Discard); !errors.Is(err, ErrTooLarge) {
		t.Errorf("op MaxBytes: err = %v, want ErrTooLarge", err)
	}
	if _, err := strict.Process(ctx, bytes.NewReader(data), Op{Width: 8, Format: PNG, MaxPixels: 100}, io.Discard); !errors.Is(err, ErrTooLarge) {
		t.Errorf("op MaxPixels: err = %v, want ErrTooLarge", err)
	}
	small := NewProcessor(Limits{MaxBytes: 100, MaxPixels: 100})
	if _, err := small.Process(ctx, bytes.NewReader(data), Op{Width: 8, Format: PNG}, io.Discard); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("processor limits: err = %v, want ErrTooLarge", err)
	}
	if _, err := small.Process(ctx, bytes.NewReader(data), Op{Width: 8, Format: PNG, MaxBytes: 1 << 20, MaxPixels: 1 << 20}, io.Discard); err != nil {
		t.Errorf("a larger per-op limit was refused: %v", err)
	}
}

func TestMaxInt64ByteLimit(t *testing.T) {
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for name, p := range map[string]Processor{
		"op":        NewProcessor(Limits{}),
		"processor": NewProcessor(Limits{MaxBytes: math.MaxInt64}),
	} {
		info, err := p.Process(ctx, bytes.NewReader(b.Bytes()), Op{Width: 8, Format: PNG, MaxBytes: math.MaxInt64}, io.Discard)
		if err != nil || info.Width != 8 {
			t.Errorf("%s: Process with a MaxInt64 byte limit: %+v, %v", name, info, err)
		}
		if _, err := p.Probe(ctx, bytes.NewReader(b.Bytes())); err != nil {
			t.Errorf("%s: Probe: %v", name, err)
		}
	}
}

func TestOpLimitsAreNotPartOfTheVariantKey(t *testing.T) {
	a := NewVariantKey("h", Op{Width: 8}, "p")
	b := NewVariantKey("h", Op{Width: 8, MaxBytes: 5, MaxPixels: 5}, "p")
	if a != b {
		t.Error("per-op limits changed the variant key")
	}
}

type opener func(context.Context, string) (io.ReadCloser, error)

func (o opener) Open(ctx context.Context, key string) (io.ReadCloser, error) { return o(ctx, key) }

func TestStorageSourceMapsMissingToErrNotFound(t *testing.T) {
	boom := errors.New("disk on fire")
	for name, tc := range map[string]struct {
		err      error
		notFound bool
	}{
		"storage":    {errors.New("storage: not found"), true},
		"wrapped":    {fmt.Errorf("get: %w", errors.New("storage: not found")), true},
		"fs":         {&fs.PathError{Op: "open", Path: "x", Err: fs.ErrNotExist}, true},
		"other":      {boom, false},
		"permission": {fs.ErrPermission, false},
	} {
		t.Run(name, func(t *testing.T) {
			src := StorageSource(opener(func(context.Context, string) (io.ReadCloser, error) { return nil, tc.err }))
			_, err := src.Open(context.Background(), "k")
			if errors.Is(err, ErrNotFound) != tc.notFound {
				t.Errorf("errors.Is(ErrNotFound) = %v for %v", !tc.notFound, err)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("original error lost: %v", err)
			}
		})
	}
}

func TestAuthorizerErrorsAreTypedSoTheyCannotLookMissing(t *testing.T) {
	svc := New(WithVariants(MemoryVariants()), WithPresets(Preset{Name: "p", Widths: []int{10}}),
		WithAuthorizer(AuthorizerFunc(func(context.Context, Ref) error { return fmt.Errorf("lookup: %w", ErrNotFound) })))
	_, err := svc.Picture(context.Background(), Stored("k"), "p")
	var ae *AuthError
	if !errors.As(err, &ae) || !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want *AuthError wrapping the authorizer error", err)
	}
	if !strings.Contains(err.Error(), "lookup") {
		t.Errorf("message lost: %v", err)
	}
}

// appSegments is n bytes of APP2 payload split into maximal segments.
func appSegments(n int) []byte {
	var out []byte
	for n > 0 {
		k := min(n, 0xFFFF-2)
		out = binary.BigEndian.AppendUint16(append(out, 0xFF, 0xE2), uint16(k+2))
		out = append(out, bytes.Repeat([]byte{'p'}, k)...)
		n -= k
	}
	return out
}

func TestEXIFAfterLargeSegmentsProbeMatchesProcess(t *testing.T) {
	seg := append(appSegments(200<<10), exifSegment(binary.LittleEndian, 6)...)
	data := withEXIF(quadrantJPEG(t), seg)
	if len(data) < 200<<10 {
		t.Fatalf("fixture is %d bytes", len(data))
	}
	p := NewProcessor(Limits{})
	probed, err := p.Probe(context.Background(), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	processed, err := p.Process(context.Background(), bytes.NewReader(data), Op{Format: PNG}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if probed.Width != 16 || probed.Height != 32 || processed.Width != probed.Width || processed.Height != probed.Height {
		t.Fatalf("Probe %dx%d, Process %dx%d; want 16x32 from both", probed.Width, probed.Height, processed.Width, processed.Height)
	}
	if probed.Format != JPEG {
		t.Errorf("format %q", probed.Format)
	}
	small := NewProcessor(Limits{MaxBytes: 100 << 10})
	if _, err := small.Probe(context.Background(), bytes.NewReader(data)); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Probe over MaxBytes while skipping segments: err = %v", err)
	}
}
