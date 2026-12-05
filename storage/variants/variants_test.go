package variants_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/variants"
)

// 1x1 lossless WebP.
const webp1x1 = "UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA=="

func pngOf(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, color.RGBA{uint8(x), uint8(y), 128, 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func jpegOf(t *testing.T, w, h int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h)), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// bombPNG is a small PNG whose header claims w x h pixels.
func bombPNG(t *testing.T, w, h uint32) []byte {
	t.Helper()

	b := pngOf(t, 1, 1)
	binary.BigEndian.PutUint32(b[16:], w)
	binary.BigEndian.PutUint32(b[20:], h)
	binary.BigEndian.PutUint32(b[29:], crc32.ChecksumIEEE(b[12:29]))
	return b
}

// countingStore counts Opens, to tell a cache hit from a miss.
type countingStore struct {
	storage.Store
	opens atomic.Int32
}

func (c *countingStore) Open(ctx context.Context, k string) (io.ReadCloser, error) {
	c.opens.Add(1)
	return c.Store.Open(ctx, k)
}

func (c *countingStore) StatMeta(ctx context.Context, k string) (storage.ObjectMeta, error) {
	return storage.StatMeta(ctx, c.Store, k)
}

type env struct {
	svc   *variants.Service
	src   *countingStore
	cache storage.Store
	now   *time.Time
}

func newEnv(t *testing.T, mut func(*variants.Config)) *env {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	e := &env{src: &countingStore{Store: storage.Memory()}, cache: storage.Disk(t.TempDir()), now: &now}
	cfg := variants.Config{
		Sources: storage.NewManager("photos", e.src), Cache: e.cache,
		Secret: []byte("variant-secret-variant-secret-32"), BaseURL: "/_fletch/variants",
		Now: func() time.Time { return *e.now },
	}
	if mut != nil {
		mut(&cfg)
	}
	svc, err := variants.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	return e
}

func (e *env) put(t *testing.T, key string, data []byte) {
	t.Helper()
	if err := e.src.Put(context.Background(), key, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
}

func (e *env) decode(t *testing.T, key string) (image.Image, string) {
	t.Helper()
	rc, err := e.cache.Open(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	img, f, err := image.Decode(rc)
	if err != nil {
		t.Fatal(err)
	}
	return img, f
}

func TestModes(t *testing.T) {
	e := newEnv(t, nil)
	e.put(t, "a.png", pngOf(t, 400, 200))
	ctx := context.Background()
	for _, c := range []struct {
		tr   variants.Transform
		w, h int
	}{
		{variants.Transform{Mode: variants.ResizeToLimit, Width: 100, Height: 100}, 100, 50},
		{variants.Transform{Mode: variants.ResizeToLimit, Width: 1000, Height: 1000}, 400, 200},
		{variants.Transform{Mode: variants.ResizeToFit, Width: 1000, Height: 1000}, 1000, 500},
		{variants.Transform{Mode: variants.ResizeToFit, Width: 0, Height: 50}, 100, 50},
		{variants.Transform{Mode: variants.ResizeToFill, Width: 100, Height: 100}, 100, 100},
		{variants.Transform{Mode: variants.ResizeToFill, Width: 300, Height: 50}, 300, 50},
	} {
		res, err := e.svc.Process(ctx, "photos", "a.png", c.tr)
		if err != nil {
			t.Fatalf("%v: %v", c.tr, err)
		}
		img, f := e.decode(t, res.Key)
		if b := img.Bounds(); b.Dx() != c.w || b.Dy() != c.h || f != "png" {
			t.Errorf("%v = %dx%d %s, want %dx%d png", c.tr, b.Dx(), b.Dy(), f, c.w, c.h)
		}
	}
}

func TestFormatsAndCaching(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	e.put(t, "p.png", pngOf(t, 64, 64))
	e.put(t, "j.jpg", jpegOf(t, 64, 64))
	wp, _ := base64.StdEncoding.DecodeString(webp1x1)
	e.put(t, "w.webp", wp)

	tr := variants.Transform{Mode: variants.ResizeToLimit, Width: 32, Height: 32, Format: variants.FormatJPEG, Quality: 70}
	res, err := e.svc.Process(ctx, "photos", "p.png", tr)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Key, "variants/") || !strings.HasSuffix(res.Key, ".jpg") || res.Cached {
		t.Fatalf("first = %+v", res)
	}
	if res.Meta.ContentType != "image/jpeg" || res.Meta.CacheControl != "public, max-age=31536000, immutable" {
		t.Fatalf("meta = %+v", res.Meta)
	}
	if _, f := e.decode(t, res.Key); f != "jpeg" {
		t.Fatalf("format = %s", f)
	}
	opens := e.src.opens.Load()
	again, err := e.svc.Process(ctx, "photos", "p.png", tr)
	if err != nil || !again.Cached || again.Key != res.Key || e.src.opens.Load() != opens {
		t.Fatalf("second = %+v %v (opens %d -> %d)", again, err, opens, e.src.opens.Load())
	}
	other, _ := e.svc.Process(ctx, "photos", "p.png", variants.Transform{Mode: variants.ResizeToLimit, Width: 16, Height: 16, Format: variants.FormatJPEG, Quality: 70})
	if other.Key == res.Key {
		t.Fatal("different transform shares a cache key")
	}
	e.put(t, "p.png", pngOf(t, 48, 48))
	changed, err := e.svc.Process(ctx, "photos", "p.png", tr)
	if err != nil || changed.Cached || changed.Key == res.Key {
		t.Fatalf("changed source reused a variant: %+v %v", changed, err)
	}

	auto := variants.Transform{Mode: variants.ResizeToLimit, Width: 32}
	jr, err := e.svc.Process(ctx, "photos", "j.jpg", auto)
	if err != nil || !strings.HasSuffix(jr.Key, ".jpg") {
		t.Fatalf("auto jpeg = %+v %v", jr, err)
	}
	if again, _ := e.svc.Process(ctx, "photos", "j.jpg", auto); !again.Cached {
		t.Fatal("auto format missed its cache")
	}
	wr, err := e.svc.Process(ctx, "photos", "w.webp", variants.Transform{Mode: variants.ResizeToFit, Width: 4, Height: 4})
	if err != nil || !strings.HasSuffix(wr.Key, ".png") {
		t.Fatalf("webp = %+v %v", wr, err)
	}
	if img, _ := e.decode(t, wr.Key); img.Bounds().Dx() != 4 {
		t.Fatalf("webp variant = %v", img.Bounds())
	}
}

func TestDecompressionBombs(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, func(c *variants.Config) { c.MaxInputPixels = 1_000_000 })
	e.put(t, "bomb.png", bombPNG(t, 50_000, 50_000))
	tr := variants.Transform{Mode: variants.ResizeToLimit, Width: 10, Height: 10}
	if _, err := e.svc.Process(ctx, "photos", "bomb.png", tr); !errors.Is(err, variants.ErrInputTooLarge) || !strings.Contains(err.Error(), "50000x50000") {
		t.Fatalf("pixel bomb = %v", err)
	}
	e.put(t, "edge.png", bombPNG(t, 1001, 1000))
	if _, err := e.svc.Process(ctx, "photos", "edge.png", tr); !errors.Is(err, variants.ErrInputTooLarge) {
		t.Fatalf("just over the pixel limit = %v", err)
	}

	small := newEnv(t, func(c *variants.Config) { c.MaxInputBytes = 1024 })
	small.put(t, "big.png", append(pngOf(t, 2, 2), make([]byte, 4096)...))
	if _, err := small.svc.Process(ctx, "photos", "big.png", tr); !errors.Is(err, variants.ErrInputTooLarge) {
		t.Fatalf("byte limit = %v", err)
	}
	if small.src.opens.Load() != 0 {
		t.Fatal("oversized source was read before its size was checked")
	}

	e.put(t, "text.png", []byte("not an image at all"))
	if _, err := e.svc.Process(ctx, "photos", "text.png", tr); !errors.Is(err, variants.ErrUnsupportedFormat) {
		t.Fatalf("garbage = %v", err)
	}
	if _, err := e.svc.Process(ctx, "photos", "missing.png", tr); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
}

func TestTransformValidation(t *testing.T) {
	e := newEnv(t, nil)
	e.put(t, "a.png", pngOf(t, 8, 8))
	for _, bad := range []variants.Transform{
		{Mode: "stretch", Width: 10},
		{Mode: variants.ResizeToFit},
		{Mode: variants.ResizeToFill, Width: 10},
		{Mode: variants.ResizeToFit, Width: 5000},
		{Mode: variants.ResizeToFit, Width: -1, Height: 4},
		{Mode: variants.ResizeToFit, Width: 10, Quality: 101},
		{Mode: variants.ResizeToFit, Width: 10, Format: "gif"},
	} {
		if _, err := e.svc.Process(context.Background(), "photos", "a.png", bad); !errors.Is(err, variants.ErrInvalidTransform) {
			t.Errorf("%+v = %v", bad, err)
		}
	}
	tr := variants.Transform{Mode: variants.ResizeToFill, Width: 20, Height: 10, Format: variants.FormatJPEG, Quality: 60}
	back, err := variants.ParseTransform(tr.String())
	if err != nil || back != tr {
		t.Fatalf("round trip %q = %+v %v", tr.String(), back, err)
	}
	for _, s := range []string{"", "fill-20x10-jpeg", "fill-20x10-jpeg-q060", "fill-20by10-jpeg-q60", "fill-+20x10-jpeg-q60"} {
		if _, err := variants.ParseTransform(s); err == nil {
			t.Errorf("ParseTransform(%q) accepted", s)
		}
	}
}

func TestHandlerSignatures(t *testing.T) {
	allowed := variants.Transform{Mode: variants.ResizeToFill, Width: 16, Height: 16}
	e := newEnv(t, func(c *variants.Config) { c.AllowedTransforms = []variants.Transform{allowed} })
	e.put(t, "u/pic one.png", pngOf(t, 64, 32))
	mux := http.NewServeMux()
	mux.Handle("/_fletch/variants/", e.svc.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()
	get := func(u string) (*http.Response, []byte) {
		resp, err := http.Get(srv.URL + u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}

	u, err := e.svc.SignedURL("photos", "u/pic one.png", allowed, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, body := get(u)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "image/png" || resp.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" || resp.Header.Get("ETag") == "" {
		t.Fatalf("valid = %d %v", resp.StatusCode, resp.Header)
	}
	if img, _, err := image.Decode(bytes.NewReader(body)); err != nil || img.Bounds().Dx() != 16 || img.Bounds().Dy() != 16 {
		t.Fatalf("served image = %v %v", img, err)
	}
	opens := e.src.opens.Load()
	if resp, _ := get(u); resp.StatusCode != 200 || e.src.opens.Load() != opens {
		t.Fatalf("cached request regenerated (opens %d -> %d)", opens, e.src.opens.Load())
	}

	parsed, _ := url.Parse(u)
	q := parsed.Query()
	swap := func(k, v string) string {
		q2 := url.Values{}
		for kk, vv := range q {
			q2[kk] = vv
		}
		q2.Set(k, v)
		return parsed.Path + "?" + q2.Encode()
	}
	for name, bad := range map[string]string{
		"transform":   swap("t", "fill-1024x1024-auto-q85"),
		"disk":        swap("d", "other"),
		"expiry":      swap("exp", "9999999999"),
		"signature":   swap("sig", strings.Repeat("ab", 32)),
		"not hex":     swap("sig", "zz"),
		"other key":   strings.Replace(u, "pic%20one", "pic%20two", 1),
		"no query":    parsed.Path,
		"unsigned rq": "/_fletch/variants/u/pic%20one.png?d=photos&t=fill-16x16-auto-q85",
	} {
		if resp, _ := get(bad); resp.StatusCode != 403 {
			t.Errorf("%s = %d", name, resp.StatusCode)
		}
	}

	notAllowed, err := e.svc.SignedURL("photos", "u/pic one.png", variants.Transform{Mode: variants.ResizeToFit, Width: 800}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	opens = e.src.opens.Load()
	if resp, _ := get(notAllowed); resp.StatusCode != 403 || e.src.opens.Load() != opens {
		t.Errorf("disallowed transform = %d", resp.StatusCode)
	}

	*e.now = e.now.Add(2 * time.Minute)
	if resp, _ := get(u); resp.StatusCode != 403 {
		t.Errorf("expired = %d", resp.StatusCode)
	}
	*e.now = e.now.Add(-2 * time.Minute)
	missing, _ := e.svc.SignedURL("photos", "u/missing.png", allowed, time.Minute)
	if resp, _ := get(missing); resp.StatusCode != 404 {
		t.Errorf("missing = %d", resp.StatusCode)
	}
	if _, err := e.svc.SignedURL("photos", "../x", allowed, time.Minute); err == nil {
		t.Error("bad key signed")
	}
	if _, err := e.svc.SignedURL("photos", "a", allowed, 0); err == nil {
		t.Error("zero ttl signed")
	}
	nosecret := newEnv(t, func(c *variants.Config) { c.Secret = nil })
	if _, err := nosecret.svc.SignedURL("photos", "a", allowed, time.Minute); err == nil {
		t.Error("signed without a secret")
	}
	rec := httptest.NewRecorder()
	nosecret.svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_fletch/variants/a?d=photos&t=x&exp=1&sig=", nil))
	if rec.Code != 403 {
		t.Errorf("handler without secret = %d", rec.Code)
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := variants.New(variants.Config{}); err == nil {
		t.Fatal("empty config accepted")
	}
	m := storage.NewManager("d", storage.Memory())
	if _, err := variants.New(variants.Config{Sources: m, Cache: storage.Memory(), AllowedTransforms: []variants.Transform{{Mode: "x"}}}); err == nil {
		t.Fatal("bad allowlist accepted")
	}
}
