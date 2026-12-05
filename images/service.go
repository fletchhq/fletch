package images

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultMaxPixels = 40_000_000
	urlPrefix        = "/_fletch/img/"
	memoLimit        = 4096
	// flightTimeout bounds a shared generation that no caller can cancel.
	flightTimeout = 2 * time.Minute
)

var (
	// ErrUnsigned is returned by URL when no signing key was configured.
	ErrUnsigned = errors.New("images: signed transforms are not enabled; use WithSignedTransforms")
	// ErrNoAuthorizer is returned for a Stored ref when no Authorizer is
	// configured: uploads are private until the app says otherwise.
	ErrNoAuthorizer = errors.New("images: stored images need an Authorizer; use WithAuthorizer")
	// ErrUnknownPreset is returned by Picture for a preset name not configured.
	ErrUnknownPreset = errors.New("images: unknown preset")
)

type config struct {
	presets    []Preset
	maxPixels  int
	maxBytes   int64
	signKey    []byte
	processor  Processor
	store      VariantStore
	sources    map[RefKind]Source
	authorizer Authorizer
	hosted     hostedConfig

	concurrency int
}

// Option configures New.
type Option func(*config)

// WithPresets adds presets to the service.
func WithPresets(presets ...Preset) Option {
	return func(c *config) { c.presets = append(c.presets, clonePresets(presets)...) }
}

// WithMaxPixels sets the largest image, in pixels, that URL will sign and
// the default processor will decode. Values of zero or less keep the
// default of 40 million.
func WithMaxPixels(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxPixels = n
		}
	}
}

// WithMaxBytes sets the largest original, in bytes, the default processor
// will read. Values of zero or less keep the default of 50 MiB.
func WithMaxBytes(n int64) Option {
	return func(c *config) {
		if n > 0 {
			c.maxBytes = n
		}
	}
}

// WithSignedTransforms enables URL by signing each transform with an
// HMAC-SHA256 of key, so a client cannot mint new sizes.
func WithSignedTransforms(key []byte) Option {
	return func(c *config) { c.signKey = slices.Clone(key) }
}

// WithProcessor replaces the pure-Go processor.
func WithProcessor(p Processor) Option { return func(c *config) { c.processor = p } }

// WithVariants replaces the disk variant store under data/variants.
func WithVariants(s VariantStore) Option { return func(c *config) { c.store = s } }

// WithSource sets the Source for one kind of Ref. The defaults are a
// StaticSource over the assets directory and no storage source.
func WithSource(kind RefKind, s Source) Option {
	return func(c *config) { c.sources[kind] = s }
}

// WithRemote turns on Remote refs for the given https origins, such as
// "https://images.example.com". Remote refs are refused without it.
func WithRemote(origins ...string) Option {
	return WithSource(KindRemote, RemoteSource(origins...))
}

// WithConcurrency caps how many originals are read and variants generated
// at once; a request over the cap waits. Each holds an original of up to
// MaxBytes, and a generation its decoded pixels too, in memory. Values of
// zero or less keep the default of GOMAXPROCS.
func WithConcurrency(n int) Option { return func(c *config) { c.concurrency = n } }

// WithAuthorizer sets the check every Stored ref passes before it is read.
func WithAuthorizer(a Authorizer) Option { return func(c *config) { c.authorizer = a } }

type local struct {
	cfg     config
	flights flightGroup
	gen     chan struct{}

	mu   sync.Mutex
	memo map[Ref]original
}

type original struct {
	hash string
	info Info
}

// New returns the default local Service: the pure-Go processor, a disk
// variant store under data/variants, and repo images from the assets
// directory. It does no I/O until it serves.
func New(opts ...Option) Service {
	cfg := config{maxPixels: defaultMaxPixels, sources: map[RefKind]Source{}}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.maxBytes == 0 {
		cfg.maxBytes = defaultMaxBytes
	}
	if cfg.processor == nil {
		cfg.processor = NewProcessor(Limits{MaxPixels: cfg.maxPixels, MaxBytes: cfg.maxBytes})
	}
	if cfg.store == nil {
		cfg.store = DiskVariants("data/variants")
	}
	if cfg.sources[KindStatic] == nil {
		cfg.sources[KindStatic] = StaticSource(rootDir("assets"))
	}
	if cfg.concurrency <= 0 {
		cfg.concurrency = runtime.GOMAXPROCS(0)
	}
	return &local{cfg: cfg, memo: map[Ref]original{}, gen: make(chan struct{}, cfg.concurrency)}
}

// rootDir opens files through os.Root, so neither ".." nor a symlink leads
// out of the directory. It does no I/O until Open.
type rootDir string

func (d rootDir) Open(name string) (fs.File, error) {
	r, err := os.OpenRoot(string(d))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := r.FS().Open(name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return f, err
}

// generate runs fn once a generation slot is free.
func (s *local) generate(ctx context.Context, fn func() error) error {
	select {
	case s.gen <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.gen }()
	return fn()
}

func (s *local) Presets() []Preset { return clonePresets(s.cfg.presets) }

func (s *local) Describe() Description {
	sources := []string{string(KindStatic), string(KindStored)}
	if s.cfg.sources[KindRemote] != nil {
		sources = append(sources, string(KindRemote))
	}
	return Description{
		Provider:         "images.local",
		Processor:        s.cfg.processor.Name(),
		Store:            s.cfg.store.Name(),
		Formats:          s.cfg.processor.Formats(),
		Sources:          sources,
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
	if err := checkOp(op, s.cfg.maxPixels); err != nil {
		return "", err
	}
	query := op.canonical()
	return urlPrefix + string(ref.kind) + "/" + url.PathEscape(ref.key) + "?" + query + "&sig=" + s.sign(ref, query), nil
}

func checkOp(op Op, maxPixels int) error {
	if op.Width < 0 || op.Height < 0 || (op.Width == 0 && op.Height == 0) {
		return fmt.Errorf("images: op needs a positive width or height, got %dx%d", op.Width, op.Height)
	}
	if op.Quality < 0 || op.Quality > 100 {
		return fmt.Errorf("images: quality %d out of range 0-100", op.Quality)
	}
	if op.Width > 0 && op.Height > 0 && int64(op.Width)*int64(op.Height) > int64(maxPixels) {
		return fmt.Errorf("images: %dx%d exceeds the %d pixel limit", op.Width, op.Height, maxPixels)
	}
	switch op.Fit {
	case "", Cover, Contain, Within:
	default:
		return fmt.Errorf("images: unknown fit %q", op.Fit)
	}
	if !formatName.MatchString(string(op.Format)) {
		return fmt.Errorf("images: invalid format %q", op.Format)
	}
	return nil
}

// formatName keeps the op's free-text fields out of the signed string's
// separators: with fit and format from fixed alphabets, the last "?" of the
// MAC input always splits the ref from the op.
var formatName = regexp.MustCompile(`^[a-z0-9]{0,16}$`)

func (s *local) sign(ref Ref, query string) string { return hex.EncodeToString(s.mac(ref, query)) }

func (s *local) mac(ref Ref, query string) []byte {
	mac := hmac.New(sha256.New, s.cfg.signKey)
	mac.Write([]byte(ref.String() + "?" + query))
	return mac.Sum(nil)
}

func (s *local) preset(name string) (Preset, bool) {
	for _, p := range s.cfg.presets {
		if p.Name == name {
			return p, true
		}
	}
	return Preset{}, false
}

func presetURL(p Preset, width int, f Format, ref Ref) string {
	return urlPrefix + "p/" + url.PathEscape(p.Name) + "/" + strconv.Itoa(width) + "/" + string(f) + "/" + string(ref.kind) + "/" + url.PathEscape(ref.key)
}

func (s *local) Picture(ctx context.Context, ref Ref, name string) (Picture, error) {
	p, ok := s.preset(name)
	if !ok {
		return Picture{}, fmt.Errorf("%w: %q", ErrUnknownPreset, name)
	}
	if err := s.authorize(ctx, ref); err != nil {
		return Picture{}, err
	}
	orig, err := s.inspect(ctx, ref)
	if err != nil {
		return Picture{}, err
	}
	pic := pictureOf(PresetVariants(p, orig.info, s.cfg.processor.Formats()), func(v Variant) string {
		return presetURL(p, v.PresetWidth, v.Op.Format, ref)
	})
	if p.Placeholder == Blur {
		pic.Placeholder, err = s.placeholder(ctx, ref, orig)
		if err != nil {
			return Picture{}, err
		}
	}
	return pic, nil
}

// pictureOf groups variants by format: the last format is the <img>
// fallback and the others become <source> elements, best first.
func pictureOf(vs []Variant, urlOf func(Variant) string) Picture {
	var pic Picture
	var formats []Format
	srcsets := map[Format][]string{}
	for _, v := range vs {
		f := v.Op.Format
		if !slices.Contains(formats, f) {
			formats = append(formats, f)
		}
		srcsets[f] = append(srcsets[f], urlOf(v)+" "+strconv.Itoa(v.Width)+"w")
		if v.Width*v.Height > pic.Width*pic.Height {
			pic.Width, pic.Height = v.Width, v.Height
		}
	}
	if len(formats) == 0 {
		return pic
	}
	last := formats[len(formats)-1]
	for _, f := range formats[:len(formats)-1] {
		pic.Sources = append(pic.Sources, PictureSource{Type: f.MediaType(), Srcset: strings.Join(srcsets[f], ", ")})
	}
	pic.Type = last.MediaType()
	pic.Srcset = strings.Join(srcsets[last], ", ")
	var fallback Variant
	for _, v := range vs {
		if v.Op.Format == last {
			fallback = v
		}
	}
	pic.Src = urlOf(fallback)
	return pic
}

// MediaType returns the MIME type of f, or "" for the zero Format, which a
// hosted service uses for "negotiated by the provider".
func (f Format) MediaType() string {
	if f == "" {
		return ""
	}
	return "image/" + string(f)
}

func (s *local) authorize(ctx context.Context, ref Ref) error {
	if ref.kind != KindStored {
		return nil
	}
	if s.cfg.authorizer == nil {
		return &AuthError{ErrNoAuthorizer}
	}
	if err := s.cfg.authorizer.Authorize(ctx, ref); err != nil {
		return &AuthError{err}
	}
	return nil
}

func (s *local) source(ref Ref) (Source, error) {
	src := s.cfg.sources[ref.kind]
	if src == nil {
		return nil, fmt.Errorf("%w: no source for %s refs", ErrNotFound, ref.kind)
	}
	return src, nil
}

// load reads an original, bounded by MaxBytes, and records its hash and
// header for later requests.
func (s *local) load(ctx context.Context, ref Ref) ([]byte, original, error) {
	src, err := s.source(ref)
	if err != nil {
		return nil, original{}, err
	}
	rc, err := src.Open(ctx, ref.key)
	if err != nil {
		return nil, original{}, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, min(s.cfg.maxBytes, math.MaxInt64-1)+1))
	if err != nil {
		return nil, original{}, err
	}
	if int64(len(data)) > s.cfg.maxBytes {
		return nil, original{}, fmt.Errorf("%w: original over %d bytes", ErrTooLarge, s.cfg.maxBytes)
	}
	info, err := s.cfg.processor.Probe(ctx, bytes.NewReader(data))
	if err != nil {
		return nil, original{}, err
	}
	info.Size = int64(len(data))
	sum := sha256.Sum256(data)
	o := original{hash: hex.EncodeToString(sum[:]), info: info}
	if ref.kind != KindStatic {
		s.mu.Lock()
		if len(s.memo) >= memoLimit {
			clear(s.memo)
		}
		s.memo[ref] = o
		s.mu.Unlock()
	}
	return data, o, nil
}

// inspect returns an original's hash and header. Stored and remote keys
// are treated as immutable and remembered; static files are re-read so dev
// edits show up.
func (s *local) inspect(ctx context.Context, ref Ref) (original, error) {
	s.mu.Lock()
	o, ok := s.memo[ref]
	s.mu.Unlock()
	if ok {
		return o, nil
	}
	err := s.generate(ctx, func() error {
		var err error
		_, o, err = s.load(ctx, ref)
		return err
	})
	return o, err
}

var placeholderOp = Op{Width: placeholderSize, Format: "placeholder"}

func (s *local) genPlaceholder(ctx context.Context, data []byte, w io.Writer) (Info, error) {
	uri, err := s.cfg.processor.Placeholder(ctx, bytes.NewReader(data), PlaceholderSpec{Kind: Blur, Width: placeholderSize})
	if err != nil {
		return Info{}, err
	}
	_, err = io.WriteString(w, uri)
	return Info{}, err
}

func (s *local) placeholder(ctx context.Context, ref Ref, orig original) (string, error) {
	b, _, err := s.variant(ctx, ref, orig, placeholderOp, s.genPlaceholder)
	if err != nil {
		return "", err
	}
	defer b.Close()
	uri, err := io.ReadAll(b)
	return string(uri), err
}

// variant returns a stored variant, generating it at most once per process
// for concurrent requests of the same key.
func (s *local) variant(ctx context.Context, ref Ref, orig original, op Op, gen func(context.Context, []byte, io.Writer) (Info, error)) (io.ReadCloser, Info, error) {
	key := NewVariantKey(orig.hash, op, s.cfg.processor.Name())
	if rc, info, err := s.cfg.store.Get(ctx, key); err == nil {
		return rc, info, nil
	} else if !errors.Is(err, ErrNotFound) {
		return nil, Info{}, err
	}
	err := s.flights.do(ctx, key, func(genCtx context.Context) error {
		if rc, _, err := s.cfg.store.Get(genCtx, key); err == nil {
			rc.Close()
			return nil
		}
		return s.generate(genCtx, func() error {
			data, fresh, err := s.load(genCtx, ref)
			if err != nil {
				return err
			}
			if fresh.hash != orig.hash {
				return fmt.Errorf("images: %s changed while it was being read; retry", ref)
			}
			var out bytes.Buffer
			info, err := gen(genCtx, data, &out)
			if err != nil {
				return err
			}
			return s.cfg.store.Put(genCtx, key, &out, info)
		})
	})
	if err != nil {
		return nil, Info{}, err
	}
	return s.cfg.store.Get(ctx, key)
}

// Prewarmer makes variants ahead of the first request, such as right after
// an upload. The local service from New implements it.
type Prewarmer interface {
	// Prewarm generates and stores every variant of ref for the named
	// presets, or for all presets when none is named, and each preset's
	// placeholder. Variants already stored are skipped. It works on behalf
	// of the app, not a visitor, so it does not call the Authorizer.
	Prewarm(ctx context.Context, ref Ref, presets ...string) error
}

func (s *local) Prewarm(ctx context.Context, ref Ref, names ...string) error {
	if ref.IsZero() {
		return errors.New("images: empty ref")
	}
	presets := s.cfg.presets
	if len(names) > 0 {
		presets = nil
		for _, name := range names {
			p, ok := s.preset(name)
			if !ok {
				return fmt.Errorf("%w: %q", ErrUnknownPreset, name)
			}
			presets = append(presets, p)
		}
	}
	return s.generate(ctx, func() error {
		data, orig, err := s.load(ctx, ref)
		if err != nil {
			return err
		}
		name := s.cfg.processor.Name()
		for _, p := range presets {
			for _, v := range PresetVariants(p, orig.info, s.cfg.processor.Formats()) {
				err := s.ensure(ctx, NewVariantKey(orig.hash, v.Op, name), func(w io.Writer) (Info, error) {
					return s.cfg.processor.Process(ctx, bytes.NewReader(data), v.Op, w)
				})
				if err != nil {
					return fmt.Errorf("images: prewarming %s %s %dw %s: %w", ref, p.Name, v.PresetWidth, v.Op.Format, err)
				}
			}
			if p.Placeholder == Blur {
				err := s.ensure(ctx, NewVariantKey(orig.hash, placeholderOp, name), func(w io.Writer) (Info, error) {
					return s.genPlaceholder(ctx, data, w)
				})
				if err != nil {
					return fmt.Errorf("images: prewarming %s %s placeholder: %w", ref, p.Name, err)
				}
			}
		}
		return nil
	})
}

// ensure stores the variant key from gen unless it is already stored.
// Caller must hold a concurrency slot from s.generate.
func (s *local) ensure(ctx context.Context, key VariantKey, gen func(io.Writer) (Info, error)) error {
	rc, _, err := s.cfg.store.Get(ctx, key)
	if err == nil {
		return rc.Close()
	}
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	var out bytes.Buffer
	info, err := gen(&out)
	if err != nil {
		return err
	}
	return s.cfg.store.Put(ctx, key, &out, info)
}

func (s *local) Handler() http.Handler { return http.HandlerFunc(s.serve) }

func (s *local) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	rest, ok := strings.CutPrefix(req.URL.EscapedPath(), urlPrefix)
	if !ok {
		http.NotFound(w, req)
		return
	}
	var ref Ref
	var op Op
	var err error
	if presetPath, isPreset := strings.CutPrefix(rest, "p/"); isPreset {
		ref, op, err = s.parsePreset(presetPath)
	} else {
		ref, op, err = s.parseSigned(rest, req.URL.Query())
	}
	if err != nil {
		writeError(w, err)
		return
	}
	if err := s.authorize(req.Context(), ref); err != nil {
		writeError(w, fmt.Errorf("%w: %v", errForbidden, err))
		return
	}
	ctx := req.Context()
	orig, err := s.inspect(ctx, ref)
	if err != nil {
		writeError(w, err)
		return
	}
	if op.Format == "" {
		op.Format = defaultFormat(orig.info.Format)
	}
	rc, info, err := s.variant(ctx, ref, orig, op, func(genCtx context.Context, data []byte, w io.Writer) (Info, error) {
		return s.cfg.processor.Process(genCtx, bytes.NewReader(data), op, w)
	})
	if err != nil {
		writeError(w, err)
		return
	}
	defer rc.Close()
	h := w.Header()
	ct := info.Format.MediaType()
	if ct == "" {
		ct = "application/octet-stream"
	}
	h.Set("Content-Type", ct)
	// A variant is only ever an image: if one is ever served as a document,
	// it gets no script, styles from elsewhere, or same-origin access.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	if ref.kind == KindStored {
		// Stored originals pass the Authorizer per request; a shared cache must not skip it.
		h.Set("Cache-Control", "private, no-store")
	} else {
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	}
	h.Set("X-Content-Type-Options", "nosniff")
	if info.Size > 0 {
		h.Set("Content-Length", strconv.FormatInt(info.Size, 10))
	}
	if req.Method == http.MethodHead {
		return
	}
	_, _ = io.Copy(w, rc)
}

var (
	errForbidden  = errors.New("forbidden")
	errBadRequest = errors.New("bad request")
)

func writeError(w http.ResponseWriter, err error) {
	code := http.StatusInternalServerError
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrUnknownPreset):
		code = http.StatusNotFound
	case errors.Is(err, errForbidden), errors.Is(err, ErrForbiddenOrigin):
		code = http.StatusForbidden
	case errors.Is(err, errBadRequest):
		code = http.StatusBadRequest
	case errors.Is(err, ErrTooLarge), errors.Is(err, ErrUnsupported):
		code = http.StatusUnprocessableEntity
	}
	http.Error(w, http.StatusText(code), code)
}

func parseRef(kind, escapedKey string) (Ref, error) {
	key, err := url.PathUnescape(escapedKey)
	if err != nil || key == "" {
		return Ref{}, fmt.Errorf("%w: bad image key", ErrNotFound)
	}
	switch k := RefKind(kind); k {
	case KindStatic, KindStored, KindRemote:
		return Ref{k, key}, nil
	}
	return Ref{}, fmt.Errorf("%w: unknown ref kind %q", ErrNotFound, kind)
}

// parsePreset reads "<preset>/<width>/<format>/<kind>/<key>". Only the
// preset's own widths and formats are served.
func (s *local) parsePreset(rest string) (Ref, Op, error) {
	parts := strings.SplitN(rest, "/", 5)
	if len(parts) != 5 {
		return Ref{}, Op{}, ErrNotFound
	}
	name, err := url.PathUnescape(parts[0])
	if err != nil {
		return Ref{}, Op{}, ErrNotFound
	}
	p, ok := s.preset(name)
	if !ok {
		return Ref{}, Op{}, fmt.Errorf("%w: %q", ErrUnknownPreset, name)
	}
	width, err := strconv.Atoi(parts[1])
	if err != nil || !slices.Contains(p.Widths, width) {
		return Ref{}, Op{}, fmt.Errorf("%w: width %s is not in preset %s", ErrNotFound, parts[1], p.Name)
	}
	format := Format(parts[2])
	if !slices.Contains(presetFormats(p, s.cfg.processor.Formats()), format) {
		return Ref{}, Op{}, fmt.Errorf("%w: format %s is not in preset %s", ErrNotFound, format, p.Name)
	}
	ref, err := parseRef(parts[3], parts[4])
	if err != nil {
		return Ref{}, Op{}, err
	}
	return ref, presetOp(p, width, format), nil
}

// parseSigned reads "<kind>/<key>?w=&h=&fit=&fmt=&q=&sig=" and checks the
// signature in constant time before anything else is looked at.
func (s *local) parseSigned(rest string, q url.Values) (Ref, Op, error) {
	if len(s.cfg.signKey) == 0 {
		return Ref{}, Op{}, ErrNotFound
	}
	kind, escaped, ok := strings.Cut(rest, "/")
	if !ok {
		return Ref{}, Op{}, ErrNotFound
	}
	ref, err := parseRef(kind, escaped)
	if err != nil {
		return Ref{}, Op{}, err
	}
	num := func(k string) (int, error) {
		v := q.Get(k)
		if v == "" {
			return 0, nil
		}
		return strconv.Atoi(v)
	}
	var op Op
	var errs [3]error
	op.Width, errs[0] = num("w")
	op.Height, errs[1] = num("h")
	op.Quality, errs[2] = num("q")
	if err := errors.Join(errs[:]...); err != nil {
		return Ref{}, Op{}, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	op.Fit = Fit(q.Get("fit"))
	op.Format = Format(q.Get("fmt"))
	want, err := hex.DecodeString(q.Get("sig"))
	if err != nil || !hmac.Equal(want, s.mac(ref, op.canonical())) {
		return Ref{}, Op{}, fmt.Errorf("%w: bad signature", errForbidden)
	}
	if err := checkOp(op, s.cfg.maxPixels); err != nil {
		return Ref{}, Op{}, fmt.Errorf("%w: %v", errBadRequest, err)
	}
	return ref, op, nil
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

type flightGroup struct {
	mu    sync.Mutex
	calls map[VariantKey]*flightCall
}

type flightCall struct {
	done chan struct{}
	err  error
}

// do runs fn once per key among concurrent callers. fn runs on its own
// goroutine with a context detached from every caller's cancellation, so a
// caller that gives up returns ctx.Err() at once while the others, and the
// variant store, still get the result.
func (g *flightGroup) do(ctx context.Context, key VariantKey, fn func(context.Context) error) error {
	g.mu.Lock()
	if g.calls == nil {
		g.calls = map[VariantKey]*flightCall{}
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
		return c.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *flightGroup) run(ctx context.Context, key VariantKey, c *flightCall, fn func(context.Context) error) {
	defer func() {
		if r := recover(); r != nil {
			c.err = fmt.Errorf("images: generating variant %s panicked: %v", key, r)
		}
		g.mu.Lock()
		delete(g.calls, key)
		g.mu.Unlock()
		close(c.done)
	}()
	ctx, cancel := context.WithTimeout(ctx, flightTimeout)
	defer cancel()
	c.err = fn(ctx)
}
