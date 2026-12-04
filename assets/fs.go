package assets

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"
)

const urlPrefix = "/assets/"

type config struct {
	cdn       string
	viteRoot  string
	viteFS    fs.FS
	devServer string
	runtime   string
}

// Option configures NewFSResolver, ImportMap, and Vite. Each ignores the
// options that do not apply to it.
type Option func(*config)

// WithCDN prefixes every resolved URL with prefix, such as
// "https://cdn.example.com". The handler still serves /assets/* as the CDN's
// origin.
func WithCDN(prefix string) Option {
	return func(c *config) { c.cdn = strings.TrimRight(prefix, "/") }
}

// FSResolver is the default Resolver: a manifest over a file system holding
// the built, fingerprinted files and their .br and .gz siblings.
type FSResolver struct {
	fsys     fs.FS
	manifest Manifest
	cfg      config
	served   map[string]Asset
}

var _ Resolver = (*FSResolver)(nil)

// NewFSResolver returns a Resolver over fsys. Manifest URLs are public paths
// under /assets/; the part after that, percent-decoded, is the file name
// inside fsys.
func NewFSResolver(fsys fs.FS, manifest Manifest, opts ...Option) *FSResolver {
	r := &FSResolver{fsys: fsys, manifest: manifest, served: make(map[string]Asset, len(manifest.Entries))}
	for _, o := range opts {
		o(&r.cfg)
	}
	for _, a := range manifest.Entries {
		escaped, ok := strings.CutPrefix(a.URL, urlPrefix)
		if !ok || escaped == "" {
			continue
		}
		if name, err := url.PathUnescape(escaped); err == nil {
			r.served[name] = a
		}
	}
	return r
}

// Resolve implements Resolver.
func (r *FSResolver) Resolve(_ context.Context, logical string) (Asset, error) {
	a, ok := r.manifest.Entries[logical]
	if !ok {
		return Asset{}, fmt.Errorf("%w: %q", ErrUnknownAsset, logical)
	}
	a.URL = r.cfg.cdn + a.URL
	return a, nil
}

// Describe implements Resolver.
func (r *FSResolver) Describe() Description {
	return Description{
		Provider:        "assets.default",
		CDN:             redactCDN(r.cfg.cdn),
		Precompress:     []string{"br", "gz"},
		SRI:             r.sriAlgorithm(),
		ManifestEntries: len(r.manifest.Entries),
	}
}

// redactCDN keeps only the scheme, host, and path of a CDN prefix, so
// credentials or tokens in it never reach AX output.
func redactCDN(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" || (u.Scheme != "" && u.Scheme != "http" && u.Scheme != "https") {
		return "[redacted]"
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return clean.String()
}

func (r *FSResolver) sriAlgorithm() string {
	keys := make([]string, 0, len(r.manifest.Entries))
	for k := range r.manifest.Entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if alg, _, ok := strings.Cut(r.manifest.Entries[k].Integrity, "-"); ok {
			return alg
		}
	}
	return ""
}

// Handler implements Resolver. It serves only files named in the manifest, so
// the file system is never browsable and siblings are reached only through
// content negotiation.
func (r *FSResolver) Handler() http.Handler {
	return http.HandlerFunc(r.serve)
}

type variant struct {
	suffix   string
	encoding string
}

var variants = []variant{{".br", "br"}, {".gz", "gzip"}}

func (r *FSResolver) serve(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	name, ok := strings.CutPrefix(req.URL.Path, urlPrefix)
	asset, known := r.served[name]
	if !ok || !known {
		http.NotFound(w, req)
		return
	}

	w.Header().Add("Vary", "Accept-Encoding")
	file, encoding := r.open(name, req.Header.Get("Accept-Encoding"))
	if file == nil {
		http.NotFound(w, req)
		return
	}
	defer file.Close()

	rs, ok := file.(io.ReadSeeker)
	if !ok {
		b, err := io.ReadAll(file)
		if err != nil {
			http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			return
		}
		rs = bytes.NewReader(b)
	}

	h := w.Header()
	ct := asset.ContentType
	if ct == "" {
		ct = mime.TypeByExtension(path.Ext(name))
	}
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	if encoding != "" {
		h.Set("Content-Encoding", encoding)
	}
	if asset.Integrity != "" {
		etag := asset.Integrity
		if encoding != "" {
			etag += "-" + encoding
		}
		h.Set("ETag", `"`+etag+`"`)
	}
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, req, name, time.Time{}, rs)
}

func (r *FSResolver) open(name, acceptEncoding string) (fs.File, string) {
	for _, v := range variants {
		if !accepts(acceptEncoding, v.encoding) {
			continue
		}
		if f, err := r.fsys.Open(name + v.suffix); err == nil {
			return f, v.encoding
		}
	}
	f, err := r.fsys.Open(name)
	if err != nil {
		return nil, ""
	}
	return f, ""
}

// accepts reports whether an Accept-Encoding header allows coding.
func accepts(header, coding string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(name), coding) {
			continue
		}
		params = strings.TrimSpace(params)
		if q, ok := strings.CutPrefix(params, "q="); ok {
			f, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
			return err == nil && f > 0
		}
		return true
	}
	return false
}
