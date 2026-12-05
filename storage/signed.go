package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	defaultSignedTTL = 15 * time.Minute
	maxFormField     = 4 << 10
	maxFormFields    = 32
)

var (
	errSignature    = errors.New("storage: bad or expired signature")
	errTooLarge     = errors.New("storage: upload exceeds the signed maximum size")
	errTooSmall     = errors.New("storage: upload is below the signed minimum size")
	errContentType  = errors.New("storage: upload Content-Type does not match the signature")
	errContentSniff = errors.New("storage: upload bytes do not match the signed Content-Type")
)

// SignedConfig configures a SignedDisk.
type SignedConfig struct {
	// Secret is the HMAC-SHA256 key, at least 16 bytes; use 32 random
	// bytes.
	Secret []byte
	// BaseURL is where Handler is mounted, such as "/_fletch/storage" or
	// "https://app.test/_fletch/storage". Its path is part of every
	// signature, so disks sharing a secret at different mounts cannot replay
	// each other's URLs.
	BaseURL string
	// DefaultTTL is how long URLs and upload signatures last when the
	// caller gives no duration. Zero means 15 minutes.
	DefaultTTL time.Duration
	// Now replaces time.Now in tests.
	Now func() time.Time
}

// SignedDisk wraps a store, typically Disk, with HMAC-signed download and
// upload URLs served by its own Handler. Every optional interface is
// passed to the inner store, natively or through the package helpers.
type SignedDisk struct {
	inner    Store
	secret   []byte
	base     string
	basePath string
	ttl      time.Duration
	now      func() time.Time
}

var (
	_ Store        = (*SignedDisk)(nil)
	_ UploadSigner = (*SignedDisk)(nil)
	_ Lister       = (*SignedDisk)(nil)
	_ Copier       = (*SignedDisk)(nil)
	_ BatchDeleter = (*SignedDisk)(nil)
	_ RangeReader  = (*SignedDisk)(nil)
	_ OptionPutter = (*SignedDisk)(nil)
	_ MetaStatter  = (*SignedDisk)(nil)
)

// NewSignedDisk returns inner with signed URLs. It does no I/O.
func NewSignedDisk(inner Store, cfg SignedConfig) (*SignedDisk, error) {
	if inner == nil {
		return nil, errors.New("storage: SignedDisk needs an inner store")
	}
	if len(cfg.Secret) < minSecretLen {
		return nil, fmt.Errorf("storage: SignedDisk needs a secret of at least %d bytes", minSecretLen)
	}
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		return nil, errors.New("storage: SignedDisk needs a BaseURL")
	}
	u, err := parseBaseURL(base)
	if err != nil {
		return nil, err
	}
	ttl := cfg.DefaultTTL
	if ttl <= 0 {
		ttl = defaultSignedTTL
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	return &SignedDisk{inner: inner, secret: append([]byte(nil), cfg.Secret...), base: base, basePath: u.Path, ttl: ttl, now: now}, nil
}

const minSecretLen = 16

func parseBaseURL(base string) (*url.URL, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, errBadBaseURL
	}
	if u.User != nil {
		return nil, errors.New("storage: signed disk base URL must not contain credentials")
	}
	bad := u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Opaque != "" || u.User != nil || strings.ContainsAny(base, "\\ \t\r\n")
	switch {
	case bad:
	case u.Scheme == "" && u.Host == "" && strings.HasPrefix(base, "/") && !strings.HasPrefix(base, "//"):
		return u, nil
	case (u.Scheme == "http" || u.Scheme == "https") && u.Host != "":
		return u, nil
	}
	return nil, errBadBaseURL
}

// errBadBaseURL leaves the URL out: a rejected one may carry a secret.
var errBadBaseURL = errors.New("storage: signed disk base URL must be an absolute path or an http(s) URL without query or fragment")

// Inner returns the wrapped store.
func (s *SignedDisk) Inner() Store { return s.inner }

// Put writes r to key in the inner store.
func (s *SignedDisk) Put(ctx context.Context, key string, r io.Reader) error {
	return s.inner.Put(ctx, key, r)
}

// Open opens key in the inner store.
func (s *SignedDisk) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.inner.Open(ctx, key)
}

// Stat returns the size and modification time of key in the inner store.
func (s *SignedDisk) Stat(ctx context.Context, key string) (ObjectInfo, error) {
	return s.inner.Stat(ctx, key)
}

// Delete removes key from the inner store.
func (s *SignedDisk) Delete(ctx context.Context, key string) error {
	return s.inner.Delete(ctx, key)
}

// List lists the inner store's objects under prefix.
func (s *SignedDisk) List(ctx context.Context, prefix string, opts ListOptions) (ListPage, error) {
	return List(ctx, s.inner, prefix, opts)
}

// Copy copies srcKey to dstKey in the inner store.
func (s *SignedDisk) Copy(ctx context.Context, srcKey, dstKey string) error {
	return Copy(ctx, s.inner, srcKey, dstKey)
}

// DeleteMany removes keys from the inner store.
func (s *SignedDisk) DeleteMany(ctx context.Context, keys []string) error {
	return DeleteMany(ctx, s.inner, keys)
}

// OpenRange opens length bytes of key from offset in the inner store.
func (s *SignedDisk) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, ObjectMeta, error) {
	return OpenRange(ctx, s.inner, key, offset, length)
}

// PutWithOptions writes r to key in the inner store with opts.
func (s *SignedDisk) PutWithOptions(ctx context.Context, key string, r io.Reader, opts PutOptions) (ObjectMeta, error) {
	return PutWithOptions(ctx, s.inner, key, r, opts)
}

// StatMeta returns the full metadata of key in the inner store.
func (s *SignedDisk) StatMeta(ctx context.Context, key string) (ObjectMeta, error) {
	return StatMeta(ctx, s.inner, key)
}

// Describe reports the wrapper and its inner provider; the secret is
// redacted.
func (s *SignedDisk) Describe() Description {
	inner := s.inner.Describe()
	set := map[string]string{
		"secret":         Redacted,
		"base_url":       s.base,
		"default_ttl":    s.ttl.String(),
		"inner_provider": inner.Provider,
	}
	for k, v := range inner.Settings {
		set["inner_"+k] = v
	}
	return Description{Provider: "storage.signed", Settings: set}
}

func (s *SignedDisk) objectURL(key string, q url.Values) string {
	parts := strings.Split(key, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return s.base + "/" + strings.Join(parts, "/") + "?" + q.Encode()
}

// sign is an HMAC over length-prefixed fields, so no field can shift into
// its neighbor. The mount path comes first, binding the signature to this
// disk; it is the path alone so that a URL signed with an absolute BaseURL
// (the CLI) verifies on a disk configured with the relative one (the app).
func (s *SignedDisk) sign(fields ...string) string {
	m := hmac.New(sha256.New, s.secret)
	for _, f := range append([]string{s.basePath}, fields...) {
		m.Write([]byte(strconv.Itoa(len(f))))
		m.Write([]byte{':'})
		m.Write([]byte(f))
	}
	return hex.EncodeToString(m.Sum(nil))
}

func (s *SignedDisk) verify(sig string, fields ...string) bool {
	got, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	want, _ := hex.DecodeString(s.sign(fields...))
	return hmac.Equal(got, want)
}

func (s *SignedDisk) expiry(ttl time.Duration) (time.Time, string) {
	if ttl <= 0 {
		ttl = s.ttl
	}
	exp := s.now().Add(ttl).Truncate(time.Second).Add(time.Second)
	return exp, strconv.FormatInt(exp.Unix(), 10)
}

func (s *SignedDisk) expired(exp string) bool {
	n, err := strconv.ParseInt(exp, 10, 64)
	return err != nil || s.now().Unix() > n
}

// SignedURL returns a download URL for key valid for ttl (DefaultTTL when
// ttl is zero).
func (s *SignedDisk) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	key, err := ValidateKey(key)
	if err != nil {
		return "", err
	}
	_, exp := s.expiry(ttl)
	q := url.Values{"exp": {exp}, "sig": {s.sign("get", key, exp)}}
	return s.objectURL(key, q), nil
}

type uploadPolicy struct {
	key, exp, contentType string
	min, max              int64
}

func (p uploadPolicy) fields(op string) []string {
	return []string{op, p.key, p.exp, p.contentType, strconv.FormatInt(p.min, 10), strconv.FormatInt(p.max, 10)}
}

func (s *SignedDisk) policy(ctx context.Context, key string, opts UploadSignOptions) (uploadPolicy, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return uploadPolicy{}, time.Time{}, err
	}
	key, err := ValidateKey(key)
	if err != nil {
		return uploadPolicy{}, time.Time{}, err
	}
	if opts.SSEKMSKeyID != "" {
		return uploadPolicy{}, time.Time{}, fmt.Errorf("%w: SignedDisk cannot encrypt with KMS", ErrUnsupported)
	}
	if opts.Expires < 0 || opts.MinSize < 0 || opts.MaxSize < 0 || (opts.MaxSize > 0 && opts.MinSize > opts.MaxSize) {
		return uploadPolicy{}, time.Time{}, errors.New("storage: invalid upload size range or expiry")
	}
	if strings.ContainsAny(opts.ContentType, "\r\n") {
		return uploadPolicy{}, time.Time{}, errors.New("storage: invalid upload Content-Type")
	}
	t, exp := s.expiry(opts.Expires)
	return uploadPolicy{key: key, exp: exp, contentType: opts.ContentType, min: opts.MinSize, max: opts.MaxSize}, t, nil
}

// PresignPut returns a URL for one HTTP PUT of key, checked by Handler.
func (s *SignedDisk) PresignPut(ctx context.Context, key string, opts UploadSignOptions) (PresignedUpload, error) {
	p, exp, err := s.policy(ctx, key, opts)
	if err != nil {
		return PresignedUpload{}, err
	}
	q := url.Values{"exp": {p.exp}, "sig": {s.sign(p.fields("put")...)}}
	if p.contentType != "" {
		q.Set("ct", p.contentType)
	}
	if p.min > 0 {
		q.Set("min", strconv.FormatInt(p.min, 10))
	}
	if p.max > 0 {
		q.Set("max", strconv.FormatInt(p.max, 10))
	}
	out := PresignedUpload{URL: s.objectURL(p.key, q), Method: http.MethodPut, Expires: exp}
	if p.contentType != "" {
		out.Headers = map[string]string{"Content-Type": p.contentType}
	}
	return out, nil
}

// PresignPost returns a form upload to BaseURL + "/", checked by Handler.
func (s *SignedDisk) PresignPost(ctx context.Context, key string, opts UploadSignOptions) (PresignedPost, error) {
	p, exp, err := s.policy(ctx, key, opts)
	if err != nil {
		return PresignedPost{}, err
	}
	fields := map[string]string{
		"key":       p.key,
		"expires":   p.exp,
		"signature": s.sign(p.fields("post")...),
	}
	if p.contentType != "" {
		fields["Content-Type"] = p.contentType
	}
	if p.min > 0 {
		fields["min-size"] = strconv.FormatInt(p.min, 10)
	}
	if p.max > 0 {
		fields["max-size"] = strconv.FormatInt(p.max, 10)
	}
	return PresignedPost{URL: s.base + "/", Fields: fields, Expires: exp}, nil
}

// Handler serves signed downloads (GET, HEAD), signed PUT uploads, and
// signed form POST uploads. Mount it at BaseURL's path, with or without
// http.StripPrefix.
func (s *SignedDisk) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead:
			s.serveDownload(w, r)
		case http.MethodPut, http.MethodPost:
			s.serveUpload(w, r)
		default:
			w.Header().Set("Allow", "GET, HEAD, PUT, POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
}

// DownloadHandler serves only signed GET and HEAD requests.
func (s *SignedDisk) DownloadHandler() http.Handler { return http.HandlerFunc(s.serveDownload) }

// UploadHandler serves only signed PUT and POST uploads.
func (s *SignedDisk) UploadHandler() http.Handler { return http.HandlerFunc(s.serveUpload) }

func (s *SignedDisk) requestKey(r *http.Request) string {
	p := r.URL.Path
	if s.basePath != "" {
		if rest, ok := strings.CutPrefix(p, s.basePath+"/"); ok {
			p = rest
		}
	}
	return strings.TrimPrefix(p, "/")
}

func (s *SignedDisk) serveDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	key, err := ValidateKey(s.requestKey(r))
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	exp := q.Get("exp")
	if !s.verify(q.Get("sig"), "get", key, exp) || s.expired(exp) {
		http.Error(w, errSignature.Error(), http.StatusForbidden)
		return
	}
	ServeObject(w, r, s.inner, key)
}

func (s *SignedDisk) serveUpload(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPut:
		s.servePut(w, r)
	case http.MethodPost:
		s.servePost(w, r)
	default:
		w.Header().Set("Allow", "PUT, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func parseSize(v string) (int64, bool) {
	if v == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil && n >= 0
}

func (s *SignedDisk) servePut(w http.ResponseWriter, r *http.Request) {
	key, err := ValidateKey(s.requestKey(r))
	if err != nil {
		http.Error(w, "bad key", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	minSize, ok1 := parseSize(q.Get("min"))
	maxSize, ok2 := parseSize(q.Get("max"))
	p := uploadPolicy{key: key, exp: q.Get("exp"), contentType: q.Get("ct"), min: minSize, max: maxSize}
	if !ok1 || !ok2 || !s.verify(q.Get("sig"), p.fields("put")...) || s.expired(p.exp) {
		http.Error(w, errSignature.Error(), http.StatusForbidden)
		return
	}
	ct := r.Header.Get("Content-Type")
	if p.contentType != "" && !sameMediaType(ct, p.contentType) {
		http.Error(w, errContentType.Error(), http.StatusUnsupportedMediaType)
		return
	}
	if p.max > 0 && r.ContentLength > p.max {
		http.Error(w, errTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	if p.contentType != "" {
		ct = p.contentType
	}
	s.store(w, r, p, r.Body, ct)
}

func (s *SignedDisk) servePost(w http.ResponseWriter, r *http.Request) {
	if s.requestKey(r) != "" {
		http.Error(w, "POST uploads go to the base URL", http.StatusNotFound)
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "expected multipart/form-data", http.StatusBadRequest)
		return
	}
	fields := map[string]string{}
	for n := 0; ; n++ {
		part, err := mr.NextPart()
		if err != nil {
			http.Error(w, "missing file field", http.StatusBadRequest)
			return
		}
		name := part.FormName()
		if name == "file" {
			minSize, ok1 := parseSize(fields["min-size"])
			maxSize, ok2 := parseSize(fields["max-size"])
			p := uploadPolicy{key: fields["key"], exp: fields["expires"], contentType: fields["Content-Type"], min: minSize, max: maxSize}
			if _, err := ValidateKey(p.key); err != nil || !ok1 || !ok2 || !s.verify(fields["signature"], p.fields("post")...) || s.expired(p.exp) {
				http.Error(w, errSignature.Error(), http.StatusForbidden)
				return
			}
			s.store(w, r, p, part, p.contentType)
			return
		}
		if n >= maxFormFields {
			http.Error(w, "too many form fields", http.StatusBadRequest)
			return
		}
		b, err := io.ReadAll(io.LimitReader(part, maxFormField+1))
		if err != nil || len(b) > maxFormField {
			http.Error(w, "form field too large", http.StatusBadRequest)
			return
		}
		fields[name] = string(b)
	}
}

func sameMediaType(got, want string) bool {
	g, _, err1 := mime.ParseMediaType(got)
	w, _, err2 := mime.ParseMediaType(want)
	if err1 != nil || err2 != nil {
		return strings.EqualFold(strings.TrimSpace(got), strings.TrimSpace(want))
	}
	return g == w
}

// sizeGuard fails the stream once it passes max, or ends short of min, so
// the atomic write of the inner store keeps nothing.
type sizeGuard struct {
	r        io.Reader
	min, max int64
	n        int64
	err      error
}

func (g *sizeGuard) Read(p []byte) (int, error) {
	if g.max > 0 && int64(len(p)) > g.max-g.n+1 {
		p = p[:g.max-g.n+1]
	}
	n, err := g.r.Read(p)
	g.n += int64(n)
	if g.max > 0 && g.n > g.max {
		g.err = errTooLarge
		return 0, g.err
	}
	if err == io.EOF && g.n < g.min {
		g.err = errTooSmall
		return n, g.err
	}
	return n, err
}

func (s *SignedDisk) store(w http.ResponseWriter, r *http.Request, p uploadPolicy, body io.Reader, contentType string) {
	g := &sizeGuard{r: body, min: p.min, max: p.max}
	var src io.Reader = g
	if p.contentType != "" {
		head := make([]byte, 512)
		n, err := io.ReadFull(g, head)
		if g.err == nil && err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			serveError(w, err)
			return
		}
		if g.err == nil && !ContentTypeMatches(p.contentType, head[:n]) {
			http.Error(w, errContentSniff.Error(), http.StatusUnsupportedMediaType)
			return
		}
		src = io.MultiReader(bytes.NewReader(head[:n]), g)
	}
	var meta ObjectMeta
	var err error
	if g.err == nil {
		meta, err = PutWithOptions(r.Context(), s.inner, p.key, src, PutOptions{ContentType: contentType})
	}
	switch {
	case errors.Is(g.err, errTooLarge):
		http.Error(w, errTooLarge.Error(), http.StatusRequestEntityTooLarge)
		return
	case errors.Is(g.err, errTooSmall):
		http.Error(w, errTooSmall.Error(), http.StatusBadRequest)
		return
	case err != nil:
		serveError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if meta.ETag != "" {
		w.Header().Set("ETag", meta.ETag)
	}
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(meta)
}
