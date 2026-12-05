// Package variants makes resized copies of stored images in pure Go, caches
// them in a store under content-addressed keys, and serves them through
// HMAC-signed URLs.
package variants

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/storage"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// Default limits and JPEG quality.
const (
	DefaultMaxInputBytes      = 25 << 20
	DefaultMaxInputPixels     = 25_000_000
	DefaultMaxOutputDimension = 4096
	DefaultQuality            = 85
	immutable                 = "public, max-age=31536000, immutable"
	// flightTimeout bounds a shared generation that no caller can cancel.
	flightTimeout = 2 * time.Minute
)

var (
	// ErrInputTooLarge is returned for a source over MaxInputBytes or
	// MaxInputPixels.
	ErrInputTooLarge = errors.New("variants: source image too large")
	// ErrUnsupportedFormat is returned for a source that is not JPEG, PNG,
	// GIF, or WebP.
	ErrUnsupportedFormat = errors.New("variants: unsupported image format")
	// ErrInvalidTransform is returned for a malformed or out-of-bounds
	// transform.
	ErrInvalidTransform = errors.New("variants: invalid transform")
	// ErrForbidden is returned by the handler for a bad, expired, or
	// disallowed signature.
	ErrForbidden = errors.New("variants: bad, expired, or disallowed signature")
)

// Mode is how a transform fits the image into Width x Height.
type Mode string

const (
	// ResizeToLimit shrinks the image to fit inside the box, keeping its
	// aspect ratio, and never enlarges it.
	ResizeToLimit Mode = "limit"
	// ResizeToFit scales the image up or down to fit inside the box.
	ResizeToFit Mode = "fit"
	// ResizeToFill scales the image to cover the box and crops the center
	// to exactly Width x Height.
	ResizeToFill Mode = "fill"
)

// Format is an output encoding.
type Format string

// The output encodings.
const (
	// FormatAuto keeps JPEG sources as JPEG and makes everything else PNG.
	FormatAuto Format = ""
	FormatJPEG Format = "jpeg"
	FormatPNG  Format = "png"
)

// Transform describes one variant. A zero Width or Height leaves that side
// free (limit and fit only). Quality applies to JPEG, 1 to 100, default 85.
type Transform struct {
	Mode    Mode
	Width   int
	Height  int
	Format  Format
	Quality int
}

func (t Transform) normalize(maxDim int) (Transform, error) {
	if t.Quality == 0 {
		t.Quality = DefaultQuality
	}
	switch {
	case t.Mode != ResizeToLimit && t.Mode != ResizeToFit && t.Mode != ResizeToFill:
		return t, fmt.Errorf("%w: mode %q", ErrInvalidTransform, t.Mode)
	case t.Format != FormatAuto && t.Format != FormatJPEG && t.Format != FormatPNG:
		return t, fmt.Errorf("%w: format %q", ErrInvalidTransform, t.Format)
	case t.Quality < 1 || t.Quality > 100:
		return t, fmt.Errorf("%w: quality %d", ErrInvalidTransform, t.Quality)
	case t.Width < 0 || t.Height < 0 || t.Width > maxDim || t.Height > maxDim:
		return t, fmt.Errorf("%w: size %dx%d outside 0..%d", ErrInvalidTransform, t.Width, t.Height, maxDim)
	case t.Width == 0 && t.Height == 0:
		return t, fmt.Errorf("%w: width or height is required", ErrInvalidTransform)
	case t.Mode == ResizeToFill && (t.Width == 0 || t.Height == 0):
		return t, fmt.Errorf("%w: fill needs both width and height", ErrInvalidTransform)
	}
	return t, nil
}

// String is the canonical form, such as "fill-200x200-jpeg-q85", used in
// signed URLs and cache keys. ParseTransform reads it back.
func (t Transform) String() string {
	f := string(t.Format)
	if f == "" {
		f = "auto"
	}
	q := t.Quality
	if q == 0 {
		q = DefaultQuality
	}
	return fmt.Sprintf("%s-%dx%d-%s-q%d", t.Mode, t.Width, t.Height, f, q)
}

// ParseTransform reads the String form.
func ParseTransform(s string) (Transform, error) {
	parts := strings.Split(s, "-")
	if len(parts) != 4 || !strings.HasPrefix(parts[3], "q") {
		return Transform{}, fmt.Errorf("%w: %q", ErrInvalidTransform, s)
	}
	ws, hs, ok := strings.Cut(parts[1], "x")
	w, err1 := strconv.Atoi(ws)
	h, err2 := strconv.Atoi(hs)
	q, err3 := strconv.Atoi(parts[3][1:])
	if !ok || err1 != nil || err2 != nil || err3 != nil {
		return Transform{}, fmt.Errorf("%w: %q", ErrInvalidTransform, s)
	}
	f := Format(parts[2])
	if f == "auto" {
		f = FormatAuto
	}
	t := Transform{Mode: Mode(parts[0]), Width: w, Height: h, Format: f, Quality: q}
	if t.String() != s {
		return Transform{}, fmt.Errorf("%w: %q is not canonical", ErrInvalidTransform, s)
	}
	return t, nil
}

// Config configures a Service.
type Config struct {
	// Sources holds the disks that source images are read from.
	Sources *storage.Manager
	// Cache stores generated variants. It may be one of the source disks.
	Cache storage.Store
	// Secret signs variant URLs with HMAC-SHA256. Required for SignedURL
	// and Handler.
	Secret []byte
	// BaseURL is where Handler is mounted, such as "/_fletch/variants".
	BaseURL string
	// AllowedTransforms, when set, is the only transforms Handler serves,
	// even with a valid signature.
	AllowedTransforms []Transform
	// Limits; zero means the Default* values.
	MaxInputBytes      int64
	MaxInputPixels     int64
	MaxOutputDimension int
	// MaxConcurrent caps how many variants are decoded and encoded at once
	// across the Service. Zero or less means GOMAXPROCS.
	MaxConcurrent int
	// Now replaces time.Now, for tests.
	Now func() time.Time
}

// Service makes and serves variants.
type Service struct {
	cfg      Config
	basePath string
	allowed  map[string]bool
	flights  flightGroup
	slots    chan struct{}
}

// Result is a variant in the cache store.
type Result struct {
	Key    string
	Meta   storage.ObjectMeta
	Cached bool
}

// New returns a Service. It does no I/O.
func New(cfg Config) (*Service, error) {
	if cfg.Sources == nil || cfg.Cache == nil {
		return nil, errors.New("variants: Sources and Cache are required")
	}
	if cfg.MaxInputBytes <= 0 {
		cfg.MaxInputBytes = DefaultMaxInputBytes
	}
	if cfg.MaxInputPixels <= 0 {
		cfg.MaxInputPixels = DefaultMaxInputPixels
	}
	if cfg.MaxOutputDimension <= 0 {
		cfg.MaxOutputDimension = DefaultMaxOutputDimension
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = runtime.GOMAXPROCS(0)
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	s := &Service{cfg: cfg, slots: make(chan struct{}, cfg.MaxConcurrent)}
	if cfg.BaseURL != "" {
		u, err := url.Parse(cfg.BaseURL)
		if err != nil || u.RawQuery != "" {
			return nil, fmt.Errorf("variants: bad BaseURL %q", cfg.BaseURL)
		}
		s.basePath = u.Path
	}
	if len(cfg.AllowedTransforms) > 0 {
		s.allowed = map[string]bool{}
		for _, t := range cfg.AllowedTransforms {
			n, err := t.normalize(cfg.MaxOutputDimension)
			if err != nil {
				return nil, err
			}
			s.allowed[n.String()] = true
		}
	}
	return s, nil
}

func ext(f Format) string {
	if f == FormatJPEG {
		return "jpg"
	}
	return "png"
}

// sourceVersion names the exact bytes of a source as cheaply as the store
// allows: its SHA-256, else its ETag, else size and modification time.
func sourceVersion(m storage.ObjectMeta) string {
	switch {
	case m.SHA256 != "":
		return "sha256:" + m.SHA256
	case m.ETag != "":
		return "etag:" + m.ETag
	default:
		return fmt.Sprintf("stat:%d:%d", m.Size, m.ModTime.UnixNano())
	}
}

// CacheKey is the variant key for a source version and a normalized
// transform: variants/<sha256>.<ext>.
func CacheKey(disk, key, version string, t Transform, out Format) string {
	h := sha256.New()
	for _, p := range []string{disk, key, version, t.String()} {
		h.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return "variants/" + hex.EncodeToString(h.Sum(nil)) + "." + ext(out)
}

// outputFormat resolves FormatAuto once the source format is known.
func outputFormat(t Transform, src string) Format {
	if t.Format != FormatAuto {
		return t.Format
	}
	if src == "jpeg" {
		return FormatJPEG
	}
	return FormatPNG
}

// Process returns the variant of sourceKey on disk, generating and caching
// it on a miss. The source's size is checked before it is read, its pixel
// count from the header before it is decoded.
func (s *Service) Process(ctx context.Context, disk, sourceKey string, t Transform) (Result, error) {
	t, err := t.normalize(s.cfg.MaxOutputDimension)
	if err != nil {
		return Result{}, err
	}
	src, err := s.cfg.Sources.Disk(disk)
	if err != nil {
		return Result{}, err
	}
	smeta, err := storage.StatMeta(ctx, src, sourceKey)
	if err != nil {
		return Result{}, err
	}
	if smeta.Size > s.cfg.MaxInputBytes {
		return Result{}, fmt.Errorf("%w: %d bytes, limit %d", ErrInputTooLarge, smeta.Size, s.cfg.MaxInputBytes)
	}
	version := sourceVersion(smeta)
	if t.Format != FormatAuto {
		key := CacheKey(disk, sourceKey, version, t, t.Format)
		if m, err := storage.StatMeta(ctx, s.cfg.Cache, key); err == nil {
			return Result{Key: key, Meta: m, Cached: true}, nil
		}
	} else {
		for _, f := range []Format{FormatJPEG, FormatPNG} {
			key := CacheKey(disk, sourceKey, version, t, f)
			if m, err := storage.StatMeta(ctx, s.cfg.Cache, key); err == nil {
				return Result{Key: key, Meta: m, Cached: true}, nil
			}
		}
	}
	flight := strings.Join([]string{disk, sourceKey, version, t.String()}, "\x00")
	return s.flights.do(ctx, flight, func(ctx context.Context) (Result, error) {
		return s.generate(ctx, src, disk, sourceKey, version, t)
	})
}

// generate makes and caches one variant, holding one of the Service's
// MaxConcurrent slots while it decodes and encodes.
func (s *Service) generate(ctx context.Context, src storage.Store, disk, sourceKey, version string, t Transform) (Result, error) {
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	data, err := s.readSource(ctx, src, sourceKey)
	if err != nil {
		return Result{}, err
	}
	img, srcFormat, err := s.decode(data)
	if err != nil {
		return Result{}, err
	}
	out := outputFormat(t, srcFormat)
	dst, err := resize(img, t, s.cfg.MaxOutputDimension, s.cfg.MaxInputPixels)
	if err != nil {
		return Result{}, err
	}
	var buf bytes.Buffer
	switch out {
	case FormatJPEG:
		err = jpeg.Encode(&buf, dst, &jpeg.Options{Quality: t.Quality})
	default:
		err = (&png.Encoder{CompressionLevel: png.DefaultCompression}).Encode(&buf, dst)
	}
	if err != nil {
		return Result{}, err
	}
	key := CacheKey(disk, sourceKey, version, t, out)
	m, err := storage.PutWithOptions(ctx, s.cfg.Cache, key, &buf, storage.PutOptions{ContentType: "image/" + string(out), CacheControl: immutable})
	if err != nil {
		return Result{}, err
	}
	return Result{Key: key, Meta: m}, nil
}

type flightGroup struct {
	mu    sync.Mutex
	calls map[string]*flightCall
}

type flightCall struct {
	done chan struct{}
	res  Result
	err  error
}

// do runs fn once per key among concurrent callers. fn runs on its own
// goroutine with a context detached from every caller's cancellation, so a
// caller that gives up returns ctx.Err() at once while the others, and the
// cache, still get the result.
func (g *flightGroup) do(ctx context.Context, key string, fn func(context.Context) (Result, error)) (Result, error) {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = map[string]*flightCall{}
	}
	c, ok := g.calls[key]
	if !ok {
		c = &flightCall{done: make(chan struct{})}
		g.calls[key] = c
		go g.run(context.WithoutCancel(ctx), key, c, fn)
	}
	g.mu.Unlock()
	select {
	case <-c.done:
		return c.res, c.err
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

func (g *flightGroup) run(ctx context.Context, key string, c *flightCall, fn func(context.Context) (Result, error)) {
	defer func() {
		if r := recover(); r != nil {
			c.err = fmt.Errorf("variants: generating variant panicked: %v", r)
		}
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(c.done)
	}()
	ctx, cancel := context.WithTimeout(ctx, flightTimeout)
	defer cancel()
	c.res, c.err = fn(ctx)
}

func (s *Service) readSource(ctx context.Context, st storage.Store, key string) ([]byte, error) {
	rc, err := st.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, s.cfg.MaxInputBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > s.cfg.MaxInputBytes {
		return nil, fmt.Errorf("%w: over %d bytes", ErrInputTooLarge, s.cfg.MaxInputBytes)
	}
	return data, nil
}

func (s *Service) decode(data []byte) (image.Image, string, error) {
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrUnsupportedFormat, err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, "", fmt.Errorf("%w: %dx%d", ErrUnsupportedFormat, cfg.Width, cfg.Height)
	}
	if int64(cfg.Width)*int64(cfg.Height) > s.cfg.MaxInputPixels {
		return nil, "", fmt.Errorf("%w: %dx%d pixels, limit %d", ErrInputTooLarge, cfg.Width, cfg.Height, s.cfg.MaxInputPixels)
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, "", fmt.Errorf("%w: %v", ErrUnsupportedFormat, err)
	}
	return img, format, nil
}

// targetSize returns the output size of a w x h image for limit and fit.
func targetSize(w, h int, t Transform) (int, int) {
	bw, bh := float64(t.Width), float64(t.Height)
	sx, sy := bw/float64(w), bh/float64(h)
	var scale float64
	switch {
	case t.Width == 0:
		scale = sy
	case t.Height == 0:
		scale = sx
	default:
		scale = min(sx, sy)
	}
	if t.Mode == ResizeToLimit && scale > 1 {
		scale = 1
	}
	return max(1, int(float64(w)*scale+0.5)), max(1, int(float64(h)*scale+0.5))
}

// fillCrop returns the centered rectangle of b with the aspect ratio of
// tw x th, the part of the source a fill keeps.
func fillCrop(b image.Rectangle, tw, th int) image.Rectangle {
	w, h := b.Dx(), b.Dy()
	cw, ch := w, h
	if int64(w)*int64(th) > int64(h)*int64(tw) {
		cw = max(1, int(float64(h)*float64(tw)/float64(th)+0.5))
	} else {
		ch = max(1, int(float64(w)*float64(th)/float64(tw)+0.5))
	}
	x0, y0 := b.Min.X+(w-cw)/2, b.Min.Y+(h-ch)/2
	return image.Rect(x0, y0, x0+cw, y0+ch)
}

// resize scales src for t into a new image no larger than maxDim on either
// side and maxPixels in area. The output size is checked before anything is
// allocated; a fill crops the source first and scales only the kept part.
func resize(src image.Image, t Transform, maxDim int, maxPixels int64) (image.Image, error) {
	b := src.Bounds()
	if t.Mode == ResizeToFill {
		if err := checkOutputPixels(t.Width, t.Height, maxPixels); err != nil {
			return nil, err
		}
		dst := image.NewRGBA(image.Rect(0, 0, t.Width, t.Height))
		draw.CatmullRom.Scale(dst, dst.Bounds(), src, fillCrop(b, t.Width, t.Height), draw.Src, nil)
		return dst, nil
	}
	tw, th := targetSize(b.Dx(), b.Dy(), t)
	if tw > maxDim || th > maxDim {
		return nil, fmt.Errorf("%w: output %dx%d exceeds %d", ErrInvalidTransform, tw, th, maxDim)
	}
	if tw == b.Dx() && th == b.Dy() {
		return src, nil
	}
	if err := checkOutputPixels(tw, th, maxPixels); err != nil {
		return nil, err
	}
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Src, nil)
	return dst, nil
}

func checkOutputPixels(w, h int, maxPixels int64) error {
	if w <= 0 || h <= 0 || maxPixels <= 0 {
		return fmt.Errorf("%w: output %dx%d pixels, limit %d", ErrInvalidTransform, w, h, maxPixels)
	}
	if int64(w) > maxPixels/int64(h) {
		return fmt.Errorf("%w: output %dx%d pixels, limit %d", ErrInvalidTransform, w, h, maxPixels)
	}
	return nil
}

func (s *Service) sign(disk, key, transform, exp string) string {
	m := hmac.New(sha256.New, s.cfg.Secret)
	for _, p := range []string{"variant", disk, key, transform, exp} {
		m.Write([]byte(strconv.Itoa(len(p)) + ":" + p))
	}
	return hex.EncodeToString(m.Sum(nil))
}

// SignedURL returns a URL under BaseURL that Handler serves until ttl
// passes.
func (s *Service) SignedURL(disk, sourceKey string, t Transform, ttl time.Duration) (string, error) {
	if len(s.cfg.Secret) == 0 || s.cfg.BaseURL == "" {
		return "", errors.New("variants: SignedURL needs Secret and BaseURL")
	}
	if ttl <= 0 {
		return "", errors.New("variants: ttl must be positive")
	}
	if _, err := storage.ValidateKey(sourceKey); err != nil {
		return "", err
	}
	t, err := t.normalize(s.cfg.MaxOutputDimension)
	if err != nil {
		return "", err
	}
	exp := strconv.FormatInt(s.cfg.Now().Add(ttl).Unix(), 10)
	ts := t.String()
	q := url.Values{"d": {disk}, "t": {ts}, "exp": {exp}, "sig": {s.sign(disk, sourceKey, ts, exp)}}
	parts := strings.Split(sourceKey, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return s.cfg.BaseURL + "/" + strings.Join(parts, "/") + "?" + q.Encode(), nil
}

// Handler serves signed variant URLs from SignedURL with immutable caching.
// Unsigned, tampered, expired, or disallowed requests get 403 before any
// image work.
func (s *Service) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if len(s.cfg.Secret) == 0 {
			http.Error(w, ErrForbidden.Error(), http.StatusForbidden)
			return
		}
		p := r.URL.Path
		if s.basePath != "" {
			p = strings.TrimPrefix(p, s.basePath)
		}
		key := strings.TrimPrefix(p, "/")
		q := r.URL.Query()
		disk, ts, exp := q.Get("d"), q.Get("t"), q.Get("exp")
		got, err := hex.DecodeString(q.Get("sig"))
		want, _ := hex.DecodeString(s.sign(disk, key, ts, exp))
		n, perr := strconv.ParseInt(exp, 10, 64)
		if err != nil || perr != nil || !hmac.Equal(got, want) || s.cfg.Now().Unix() > n {
			http.Error(w, ErrForbidden.Error(), http.StatusForbidden)
			return
		}
		t, err := ParseTransform(ts)
		if err != nil {
			http.Error(w, "bad transform", http.StatusBadRequest)
			return
		}
		if s.allowed != nil && !s.allowed[t.String()] {
			http.Error(w, ErrForbidden.Error(), http.StatusForbidden)
			return
		}
		res, err := s.Process(r.Context(), disk, key, t)
		if err != nil {
			switch {
			case errors.Is(err, storage.ErrNotFound), errors.Is(err, storage.ErrUnknownDisk):
				http.Error(w, "not found", http.StatusNotFound)
			case errors.Is(err, ErrInputTooLarge):
				http.Error(w, "source image too large", http.StatusRequestEntityTooLarge)
			case errors.Is(err, ErrUnsupportedFormat):
				http.Error(w, "unsupported image", http.StatusUnsupportedMediaType)
			case errors.Is(err, ErrInvalidTransform), errors.Is(err, storage.ErrInvalidKey):
				http.Error(w, "bad request", http.StatusBadRequest)
			default:
				http.Error(w, "variant failed", http.StatusInternalServerError)
			}
			return
		}
		storage.ServeObject(w, r, s.cfg.Cache, res.Key)
	})
}
