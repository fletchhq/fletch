// Package imagestest is the conformance suite for image providers. A
// Processor, VariantStore, or Service is supported when it passes Run.
package imagestest

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/images"
)

// Suite says what to test. Nil parts are skipped.
type Suite struct {
	// Processor is the processor under test.
	Processor images.Processor
	// MaxBytes is the Processor's byte limit. When set, Probe must stop
	// reading an endless header with images.ErrTooLarge.
	MaxBytes int64
	// NewStore returns an empty VariantStore.
	NewStore func(t *testing.T) images.VariantStore
	// NewService returns a Service configured from f.
	NewService func(t *testing.T, f Fixture) images.Service
}

// Fixture is the configuration NewService must apply.
type Fixture struct {
	Presets    []images.Preset
	SigningKey []byte
	// Static holds repo images; the suite uses "img/photo.png".
	Static fs.FS
	// Stored holds uploads; the suite uses "u/1.png".
	Stored     images.Opener
	Authorizer images.Authorizer
	// Processor must be used for every encode, so the suite can count them.
	Processor images.Processor
}

const (
	srcW, srcH = 400, 300
	staticKey  = "img/photo.png"
	storedKey  = "u/1.png"
)

// Run runs every part of s that is set.
func Run(t *testing.T, s Suite) {
	t.Helper()

	if s.Processor != nil {
		t.Run("Processor", func(t *testing.T) { testProcessor(t, s.Processor, s.MaxBytes) })
	}
	if s.NewStore != nil {
		t.Run("VariantStore", func(t *testing.T) { testStore(t, s.NewStore) })
	}
	if s.NewService != nil {
		t.Run("Service", func(t *testing.T) { testService(t, s) })
	}
}

// Photo returns a w x h gradient in format f ("png", "jpeg", or "gif").
func Photo(t testing.TB, f string, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x * 255 / w), uint8(y * 255 / h), 128, 255})
		}
	}
	var b bytes.Buffer
	var err error
	switch f {
	case "png":
		err = png.Encode(&b, img)
	case "jpeg":
		err = jpeg.Encode(&b, img, nil)
	case "gif":
		err = gif.Encode(&b, img, nil)
	default:
		err = fmt.Errorf("unknown format %q", f)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// pngHeader is a PNG signature and IHDR that declare w x h pixels and
// nothing else: decoding it would allocate w*h*4 bytes.
func pngHeader(w, h uint32) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = 8, 6
	_ = binary.Write(&b, binary.BigEndian, uint32(len(ihdr)))
	chunk := append([]byte("IHDR"), ihdr...)
	b.Write(chunk)
	_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(chunk))
	return b.Bytes()
}

// endlessJPEG is a JPEG start marker followed by APP1 segments forever, so
// a header reader without a byte limit never reaches a frame header.
type endlessJPEG struct {
	pending []byte
	read    atomic.Int64
}

func (e *endlessJPEG) Read(p []byte) (int, error) {
	if e.pending == nil {
		e.pending = []byte{0xFF, 0xD8}
	}
	if len(e.pending) == 0 {
		e.pending = append([]byte{0xFF, 0xE1, 0xFF, 0xFF}, make([]byte, 0xFFFF-2)...)
	}
	n := copy(p, e.pending)
	e.pending = e.pending[n:]
	e.read.Add(int64(n))
	return n, nil
}

func decodeSize(t *testing.T, b []byte) (string, int, int) {
	t.Helper()
	cfg, format, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("output does not decode: %v", err)
	}
	return format, cfg.Width, cfg.Height
}

func testProcessor(t *testing.T, p images.Processor, maxBytes int64) {
	t.Helper()

	ctx := context.Background()
	if p.Name() == "" || p.Describe().Name == "" {
		t.Error("Name and Describe().Name must be set")
	}
	if len(p.Formats()) == 0 {
		t.Fatal("Formats() is empty")
	}

	t.Run("Probe", func(t *testing.T) {
		for _, f := range []string{"png", "jpeg", "gif"} {
			info, err := p.Probe(ctx, bytes.NewReader(Photo(t, f, srcW, srcH)))
			if err != nil {
				t.Errorf("%s: %v", f, err)
				continue
			}
			if string(info.Format) != f || info.Width != srcW || info.Height != srcH {
				t.Errorf("%s: Probe = %+v", f, info)
			}
		}
	})

	t.Run("MaxPixels", func(t *testing.T) {
		bomb := pngHeader(100_000, 100_000)
		if _, err := p.Probe(ctx, bytes.NewReader(bomb)); !errors.Is(err, images.ErrTooLarge) {
			t.Errorf("Probe of a 10 gigapixel header: err = %v, want ErrTooLarge", err)
		}
		var out bytes.Buffer
		if _, err := p.Process(ctx, bytes.NewReader(bomb), images.Op{Width: 10, Format: p.Formats()[0]}, &out); !errors.Is(err, images.ErrTooLarge) {
			t.Errorf("Process of a 10 gigapixel header: err = %v, want ErrTooLarge", err)
		}
	})

	if maxBytes > 0 {
		t.Run("MaxBytes", func(t *testing.T) {
			r := &endlessJPEG{}
			if _, err := p.Probe(ctx, r); !errors.Is(err, images.ErrTooLarge) {
				t.Fatalf("Probe of an endless header: err = %v, want ErrTooLarge", err)
			}
			if got := r.read.Load(); got > maxBytes+1<<16 {
				t.Errorf("Probe read %d bytes with a %d byte limit", got, maxBytes)
			}
			big := append(Photo(t, "png", 8, 8), make([]byte, maxBytes)...)
			if _, err := p.Process(ctx, bytes.NewReader(big), images.Op{Width: 4, Format: p.Formats()[0]}, io.Discard); !errors.Is(err, images.ErrTooLarge) {
				t.Errorf("Process over MaxBytes: err = %v, want ErrTooLarge", err)
			}
		})
	}

	t.Run("Process", func(t *testing.T) {
		src := Photo(t, "png", srcW, srcH)
		tests := []struct {
			op   images.Op
			w, h int
		}{
			{images.Op{Width: 100, Height: 100, Fit: images.Cover}, 100, 100},
			{images.Op{Width: 200, Height: 200, Fit: images.Contain}, 200, 150},
			{images.Op{Width: 800, Height: 800, Fit: images.Contain}, 800, 600},
			{images.Op{Width: 800, Height: 800, Fit: images.Within}, srcW, srcH},
			{images.Op{Width: 100, Fit: images.Within}, 100, 75},
			{images.Op{Height: 150, Fit: images.Within}, 200, 150},
		}
		for _, f := range p.Formats() {
			for _, tt := range tests {
				op := tt.op
				op.Format = f
				var out bytes.Buffer
				info, err := p.Process(ctx, bytes.NewReader(src), op, &out)
				if err != nil {
					t.Errorf("%+v: %v", op, err)
					continue
				}
				format, w, h := decodeSize(t, out.Bytes())
				if w != tt.w || h != tt.h || info.Width != w || info.Height != h || images.Format(format) != f || info.Format != f {
					t.Errorf("%+v: got %s %dx%d (info %+v), want %s %dx%d", op, format, w, h, info, f, tt.w, tt.h)
				}
				if info.Size != int64(out.Len()) {
					t.Errorf("%+v: info.Size = %d, wrote %d", op, info.Size, out.Len())
				}
			}
		}
	})

	t.Run("Placeholder", func(t *testing.T) {
		uri, err := p.Placeholder(ctx, bytes.NewReader(Photo(t, "jpeg", srcW, srcH)), images.PlaceholderSpec{Kind: images.Blur, Width: 16})
		if err != nil {
			t.Fatal(err)
		}
		mediaType, data, ok := strings.Cut(strings.TrimPrefix(uri, "data:"), ";base64,")
		if !ok || !strings.HasPrefix(mediaType, "image/") {
			t.Fatalf("placeholder is not a base64 image data: URI: %.60q", uri)
		}
		raw, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			t.Fatal(err)
		}
		if _, w, _ := decodeSize(t, raw); w > 32 || len(uri) > 2048 {
			t.Errorf("placeholder is %dpx wide and %d bytes; want tiny", w, len(uri))
		}
		if uri, err := p.Placeholder(ctx, bytes.NewReader(nil), images.PlaceholderSpec{Kind: images.None}); err != nil || uri != "" {
			t.Errorf("None placeholder = %q, %v", uri, err)
		}
	})
}

func testStore(t *testing.T, newStore func(t *testing.T) images.VariantStore) {
	t.Helper()

	ctx := context.Background()
	key := images.NewVariantKey("hash", images.Op{Width: 1}, "test")
	other := images.NewVariantKey("hash", images.Op{Width: 2}, "test")
	payload := bytes.Repeat([]byte("variant-bytes "), 1000)
	info := images.Info{Format: images.PNG, Width: 10, Height: 20}

	read := func(t *testing.T, s images.VariantStore, k images.VariantKey) ([]byte, images.Info) {
		t.Helper()
		rc, got, err := s.Get(ctx, k)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return b, got
	}

	t.Run("NotFound", func(t *testing.T) {
		if _, _, err := newStore(t).Get(ctx, key); !errors.Is(err, images.ErrNotFound) {
			t.Fatalf("Get of a missing key: err = %v", err)
		}
	})

	t.Run("PutGet", func(t *testing.T) {
		s := newStore(t)
		if s.Name() == "" {
			t.Error("Name() is empty")
		}
		if err := s.Put(ctx, key, bytes.NewReader(payload), info); err != nil {
			t.Fatal(err)
		}
		b, got := read(t, s, key)
		if !bytes.Equal(b, payload) || got.Format != info.Format || got.Width != info.Width || got.Height != info.Height {
			t.Fatalf("Get = %d bytes, %+v", len(b), got)
		}
		if _, _, err := s.Get(ctx, other); !errors.Is(err, images.ErrNotFound) {
			t.Fatalf("other key: err = %v", err)
		}
	})

	t.Run("Idempotent", func(t *testing.T) {
		s := newStore(t)
		for range 3 {
			if err := s.Put(ctx, key, bytes.NewReader(payload), info); err != nil {
				t.Fatal(err)
			}
		}
		if b, _ := read(t, s, key); !bytes.Equal(b, payload) {
			t.Fatal("repeated Put changed the bytes")
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		s := newStore(t)
		var wg sync.WaitGroup
		errs := make(chan error, 64)
		for range 16 {
			wg.Go(func() {
				if err := s.Put(ctx, key, bytes.NewReader(payload), info); err != nil {
					errs <- err
				}
			})
			wg.Go(func() {
				rc, _, err := s.Get(ctx, key)
				if errors.Is(err, images.ErrNotFound) {
					return
				}
				if err != nil {
					errs <- err
					return
				}
				defer rc.Close()
				if b, _ := io.ReadAll(rc); !bytes.Equal(b, payload) {
					errs <- fmt.Errorf("concurrent Get saw %d of %d bytes", len(b), len(payload))
				}
			})
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
		if b, _ := read(t, s, key); !bytes.Equal(b, payload) {
			t.Fatal("bytes differ after concurrent Puts")
		}
	})
}

// countingProcessor counts Process calls.
type countingProcessor struct {
	images.Processor
	processes atomic.Int32
}

func (c *countingProcessor) Process(ctx context.Context, r io.Reader, op images.Op, w io.Writer) (images.Info, error) {
	c.processes.Add(1)
	return c.Processor.Process(ctx, r, op, w)
}

type mapOpener map[string][]byte

func (m mapOpener) Open(_ context.Context, key string) (io.ReadCloser, error) {
	b, ok := m[key]
	if !ok {
		return nil, images.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func fetch(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

var suitePresets = []images.Preset{
	{Name: "card", Widths: []int{100, 200}, Aspect: images.Ratio(4, 3), Fit: images.Cover, Formats: []images.Format{images.JPEG}, Placeholder: images.Blur},
	{Name: "thumb", Widths: []int{50}, Aspect: images.Ratio(1, 1)},
}

func testService(t *testing.T, s Suite) {
	t.Helper()

	ctx := context.Background()
	photo := Photo(t, "png", srcW, srcH)
	secret := []byte("imagestest-signing-secret-0123456789")
	var allow atomic.Bool
	var authCalls atomic.Int32
	proc := &countingProcessor{Processor: s.Processor}
	if proc.Processor == nil {
		t.Fatal("Suite.Processor is required to test a Service")
	}
	fixture := Fixture{
		Presets:    suitePresets,
		SigningKey: secret,
		Static:     fstest.MapFS{staticKey: {Data: photo}},
		Stored:     mapOpener{storedKey: photo},
		Authorizer: images.AuthorizerFunc(func(_ context.Context, ref images.Ref) error {
			authCalls.Add(1)
			if ref.Kind() != images.KindStored {
				return fmt.Errorf("unexpected Authorize call for %s", ref)
			}
			if !allow.Load() {
				return errors.New("denied")
			}
			return nil
		}),
		Processor: proc,
	}
	svc := s.NewService(t, fixture)
	h := svc.Handler()
	if h == nil {
		t.Fatal("Handler() is nil")
	}

	t.Run("PresetBounds", func(t *testing.T) {
		pic, err := svc.Picture(ctx, images.Static(staticKey), "card")
		if err != nil {
			t.Fatal(err)
		}
		if pic.Width != 200 || pic.Height != 150 || pic.Type != "image/jpeg" || len(pic.Sources) != 0 {
			t.Fatalf("Picture = %+v", pic)
		}
		if !strings.HasPrefix(pic.Placeholder, "data:image/") {
			t.Fatalf("blur preset has no placeholder: %.40q", pic.Placeholder)
		}
		entries := strings.Split(pic.Srcset, ", ")
		if len(entries) != 2 {
			t.Fatalf("srcset = %q", pic.Srcset)
		}
		for i, e := range entries {
			u, desc, _ := strings.Cut(e, " ")
			rec := fetch(h, u)
			if rec.Code != 200 {
				t.Fatalf("GET %s = %d", u, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
				t.Errorf("Content-Type = %q", ct)
			}
			if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
				t.Errorf("Cache-Control = %q", cc)
			}
			_, w, hgt := decodeSize(t, rec.Body.Bytes())
			want := []int{100, 200}[i]
			if w != want || hgt != want*3/4 || desc != fmt.Sprintf("%dw", want) {
				t.Errorf("%s: %dx%d for %s", u, w, hgt, desc)
			}
		}
		u, _, _ := strings.Cut(entries[0], " ")
		for name, bad := range map[string]string{
			"width":  strings.Replace(u, "/100/", "/101/", 1),
			"format": strings.Replace(u, "/jpeg/", "/png/", 1),
			"preset": strings.Replace(u, "/card/", "/nope/", 1),
		} {
			if rec := fetch(h, bad); rec.Code != http.StatusNotFound {
				t.Errorf("%s outside the preset: %s = %d, want 404", name, bad, rec.Code)
			}
		}
		if _, err := svc.Picture(ctx, images.Static(staticKey), "nope"); err == nil {
			t.Error("Picture with an unknown preset succeeded")
		}
		if _, err := svc.Picture(ctx, images.Static("img/missing.png"), "card"); err == nil {
			t.Error("Picture of a missing image succeeded")
		}
	})

	t.Run("SignedURL", func(t *testing.T) {
		op := images.Op{Width: 120, Height: 120, Fit: images.Cover, Format: images.PNG}
		raw, err := svc.URL(ctx, images.Static(staticKey), op)
		if err != nil {
			t.Fatal(err)
		}
		rec := fetch(h, raw)
		if rec.Code != 200 {
			t.Fatalf("GET signed %s = %d", raw, rec.Code)
		}
		if f, w, hgt := decodeSize(t, rec.Body.Bytes()); f != "png" || w != 120 || hgt != 120 {
			t.Fatalf("signed variant = %s %dx%d", f, w, hgt)
		}
		u, _ := url.Parse(raw)
		tamper := func(k, v string) string {
			q := u.Query()
			if v == "" {
				q.Del(k)
			} else {
				q.Set(k, v)
			}
			c := *u
			c.RawQuery = q.Encode()
			return c.String()
		}
		sig := u.Query().Get("sig")
		flipped := []byte(sig)
		flipped[0] = "0123456789abcdef"[(strings.IndexByte("0123456789abcdef", flipped[0])+1)%16]
		for name, bad := range map[string]string{
			"width":     tamper("w", "4000"),
			"format":    tamper("fmt", "jpeg"),
			"signature": tamper("sig", string(flipped)),
			"no sig":    tamper("sig", ""),
			"short sig": tamper("sig", sig[:10]),
			"ref":       strings.Replace(raw, "photo.png", "other.png", 1),
		} {
			if rec := fetch(h, bad); rec.Code == 200 {
				t.Errorf("tampered %s was served: %s", name, bad)
			}
		}
		unsigned := s.NewService(t, Fixture{Presets: suitePresets, Static: fixture.Static, Processor: proc})
		if _, err := unsigned.URL(ctx, images.Static(staticKey), op); err == nil {
			t.Error("URL without a signing key succeeded")
		}
		if rec := fetch(unsigned.Handler(), raw); rec.Code == 200 {
			t.Error("a service without a signing key served a signed URL")
		}
	})

	t.Run("Authorizer", func(t *testing.T) {
		ref := images.Stored(storedKey)
		allow.Store(false)
		before := authCalls.Load()
		if _, err := svc.Picture(ctx, ref, "thumb"); err == nil {
			t.Fatal("Picture of a denied stored ref succeeded")
		}
		allow.Store(true)
		pic, err := svc.Picture(ctx, ref, "thumb")
		if err != nil {
			t.Fatal(err)
		}
		allow.Store(false)
		if rec := fetch(h, pic.Src); rec.Code != http.StatusForbidden {
			t.Fatalf("denied GET %s = %d, want 403", pic.Src, rec.Code)
		}
		allow.Store(true)
		if rec := fetch(h, pic.Src); rec.Code != 200 {
			t.Fatalf("allowed GET %s = %d", pic.Src, rec.Code)
		}
		if authCalls.Load()-before < 4 {
			t.Errorf("Authorize ran %d times for 4 stored reads", authCalls.Load()-before)
		}
		static := authCalls.Load()
		if _, err := svc.Picture(ctx, images.Static(staticKey), "thumb"); err != nil {
			t.Fatal(err)
		}
		if authCalls.Load() != static {
			t.Error("Authorize ran for a static ref")
		}
	})

	t.Run("Singleflight", func(t *testing.T) {
		raw, err := svc.URL(ctx, images.Static(staticKey), images.Op{Width: 77, Height: 33, Fit: images.Cover, Format: images.JPEG})
		if err != nil {
			t.Fatal(err)
		}
		before := proc.processes.Load()
		var wg sync.WaitGroup
		bodies := make([][]byte, 32)
		codes := make([]int, 32)
		for i := range bodies {
			wg.Go(func() {
				rec := fetch(h, raw)
				codes[i], bodies[i] = rec.Code, rec.Body.Bytes()
			})
		}
		wg.Wait()
		for i := range bodies {
			if codes[i] != 200 || !bytes.Equal(bodies[i], bodies[0]) {
				t.Fatalf("request %d: %d, %d bytes", i, codes[i], len(bodies[i]))
			}
		}
		if n := proc.processes.Load() - before; n != 1 {
			t.Fatalf("32 concurrent cold requests ran %d encodes, want 1", n)
		}
	})

	t.Run("Describe", func(t *testing.T) {
		d := svc.Describe()
		if d.Provider == "" || len(d.Presets) != len(suitePresets) || !d.SignedTransforms {
			t.Errorf("Describe() = %+v", d)
		}
		b, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, leak := range []string{string(secret), fmt.Sprintf("%x", secret), base64.StdEncoding.EncodeToString(secret)} {
			if bytes.Contains(b, []byte(leak)) {
				t.Fatalf("Describe leaks the signing key: %s", b)
			}
		}
	})
}
