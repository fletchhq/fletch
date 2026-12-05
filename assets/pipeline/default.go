package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/fletchhq/fletch/assets"
)

const (
	urlPrefix = "/assets/"
	genDir    = "gen"
)

type config struct {
	transformers []Transformer
	devDir       string
	noTailwind   bool
}

// Option configures New.
type Option func(*config)

// WithTransformers adds app transformers. They are tried in order, before
// the defaults.
func WithTransformers(ts ...Transformer) Option {
	return func(c *config) { c.transformers = append(c.transformers, ts...) }
}

// WithoutTailwind never runs or downloads Tailwind: every stylesheet is
// bundled with CSSImports. Without this option, only a stylesheet that uses
// a Tailwind directive (directly or through a relative @import) goes to
// Tailwind.
func WithoutTailwind() Option { return func(c *config) { c.noTailwind = true } }

// WithDevDir sets where dev builds are written. Default: .fletch/dev/assets.
func WithDevDir(dir string) Option { return func(c *config) { c.devDir = dir } }

// Default is the default Pipeline: Tailwind for CSS that uses it and
// bundled @imports for the rest, esbuild for entry
// points under js/, and copy for the rest, with fingerprinting, url()
// rewriting, SRI, and .br/.gz siblings.
type Default struct {
	root         string
	transformers []Transformer
	devDir       string

	emitMu sync.Mutex

	devMu   sync.Mutex
	devDeps map[string][]string
}

var _ Pipeline = (*Default)(nil)

// New returns the default pipeline over the source assets in root, such as
// "assets". Plugin artifacts from Emit are kept in root/gen, so they can
// be committed and rebuilt only when a plugin's inputs change.
func New(root string, opts ...Option) *Default {
	cfg := config{devDir: filepath.Join(".fletch", "dev", "assets")}
	for _, o := range opts {
		o(&cfg)
	}
	css := Transformer(cssAuto{tailwind: Tailwind(root), plain: CSSImports()})
	if cfg.noTailwind {
		css = CSSImports()
	}
	ts := append(cfg.transformers, css, ESBuild(root), Copy())
	return &Default{root: root, transformers: ts, devDir: cfg.devDir, devDeps: map[string][]string{}}
}

func (p *Default) pick(logical string) Transformer {
	for _, t := range p.transformers {
		if t.Match(logical) {
			return t
		}
	}
	return nil
}

// sources lists the logical source paths under root, skipping dotfiles and
// the generated artifacts in gen/.
func (p *Default) sources() ([]string, error) {
	var out []string
	err := fs.WalkDir(os.DirFS(p.root), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") || name == genDir {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.IsDir() {
			out = append(out, name)
		}
		return nil
	})
	return out, err
}

type built struct {
	file      File
	finalName string
	integrity string
}

// Build implements Pipeline.
func (p *Default) Build(ctx context.Context, dst string) (*assets.Manifest, error) {
	logicals, err := p.sources()
	if err != nil {
		return nil, err
	}
	src, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	outputs := map[string]File{}
	for _, logical := range logicals {
		t := p.pick(logical)
		if t == nil {
			continue
		}
		out, err := t.Transform(ctx, Input{Logical: logical, Src: src.FS(), Mode: Prod})
		if err != nil {
			return nil, fmt.Errorf("pipeline: %s (%s): %w", logical, t.Name(), err)
		}
		for _, f := range out.Files {
			if f.Path, err = outputPath(f.Path); err != nil {
				return nil, fmt.Errorf("pipeline: %s (%s): %w", logical, t.Name(), err)
			}
			if _, dup := outputs[f.Path]; dup {
				return nil, fmt.Errorf("pipeline: two sources produce %s", f.Path)
			}
			outputs[f.Path] = f
		}
	}

	m := &assets.Manifest{Entries: map[string]assets.Asset{}, Built: time.Now().UTC().Format(time.RFC3339)}
	var files []built
	add := func(f File, finalName string) {
		integrity := sri(f.Data)
		files = append(files, built{file: f, finalName: finalName, integrity: integrity})
		m.Entries[f.Path] = assets.Asset{Logical: f.Path, URL: urlPrefix + escapePath(finalName), Integrity: integrity, ContentType: contentType(f)}
	}

	names := make([]string, 0, len(outputs))
	for name := range outputs {
		names = append(names, name)
	}
	sort.Strings(names)
	var css []string
	for _, name := range names {
		if path.Ext(name) == ".css" {
			css = append(css, name)
			continue
		}
		f := outputs[name]
		add(f, fingerprint(f.Path, f.Data))
	}
	if err := addGenerated(src, add); err != nil {
		return nil, err
	}
	for _, name := range css {
		f := outputs[name]
		f.Data = rewriteCSSURLs(f.Path, f.Data, m)
		add(f, fingerprint(f.Path, f.Data))
	}

	if err := os.MkdirAll(dst, 0o755); err != nil {
		return nil, err
	}
	out, err := os.OpenRoot(dst)
	if err != nil {
		return nil, err
	}
	defer out.Close()
	for _, b := range files {
		if err := writeBuilt(out, b); err != nil {
			return nil, err
		}
	}
	mj, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFile(out, assets.ManifestFile, mj); err != nil {
		return nil, err
	}
	return m, nil
}

// outputPath checks a transformer's output path: it must be a plain
// slash-separated relative path, with no ".", "..", or empty elements.
func outputPath(name string) (string, error) {
	slashed := filepath.ToSlash(name)
	if !fs.ValidPath(slashed) || slashed == "." || !filepath.IsLocal(filepath.FromSlash(slashed)) {
		return "", fmt.Errorf("invalid output path %q", name)
	}
	return slashed, nil
}

// escapePath percent-encodes each element of a slash-separated file name for
// use in a URL path.
func escapePath(name string) string {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// addGenerated adds the content-addressed artifacts in gen/ under their own
// names: they are already fingerprinted.
func addGenerated(src *os.Root, add func(File, string)) error {
	entries, err := fs.ReadDir(src.FS(), genDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		logical := genDir + "/" + e.Name()
		data, err := src.ReadFile(logical)
		if err != nil {
			return err
		}
		add(File{Path: logical, Data: data}, logical)
	}
	return nil
}

func writeBuilt(dst *os.Root, b built) error {
	name := b.finalName
	if err := writeFile(dst, name, b.file.Data); err != nil {
		return err
	}
	if !compressible(b.finalName) {
		return nil
	}
	br, gz, err := compress(b.file.Data)
	if err != nil {
		return err
	}
	if len(br) < len(b.file.Data) {
		if err := writeFile(dst, name+".br", br); err != nil {
			return err
		}
	}
	if len(gz) < len(b.file.Data) {
		if err := writeFile(dst, name+".gz", gz); err != nil {
			return err
		}
	}
	return nil
}

// writeFile writes the slash-separated name inside root; os.Root refuses
// any path or symlink that leads out of it.
func writeFile(root *os.Root, name string, data []byte) error {
	if dir := path.Dir(name); dir != "." {
		if err := root.MkdirAll(filepath.FromSlash(dir), 0o755); err != nil {
			return err
		}
	}
	return root.WriteFile(filepath.FromSlash(name), data, 0o644)
}

// fingerprint inserts the first 8 hex digits of the content's SHA-256
// before the extension: "js/app.js" becomes "js/app.1a2b3c4d.js".
func fingerprint(logical string, data []byte) string {
	sum := sha256.Sum256(data)
	ext := path.Ext(logical)
	return strings.TrimSuffix(logical, ext) + "." + hex.EncodeToString(sum[:4]) + ext
}

func sri(data []byte) string {
	sum := sha512.Sum384(data)
	return "sha384-" + base64.StdEncoding.EncodeToString(sum[:])
}

func contentType(f File) string {
	if f.ContentType != "" {
		return f.ContentType
	}
	return mime.TypeByExtension(path.Ext(f.Path))
}

var compressibleExts = map[string]bool{
	".css": true, ".js": true, ".mjs": true, ".json": true, ".map": true, ".svg": true,
	".html": true, ".txt": true, ".xml": true, ".wasm": true, ".ico": true,
}

func compressible(name string) bool { return compressibleExts[strings.ToLower(path.Ext(name))] }

func compress(data []byte) (br, gz []byte, err error) {
	var b bytes.Buffer
	bw := brotli.NewWriterLevel(&b, brotli.BestCompression)
	if _, err := bw.Write(data); err != nil {
		return nil, nil, err
	}
	if err := bw.Close(); err != nil {
		return nil, nil, err
	}
	var g bytes.Buffer
	gw, err := gzip.NewWriterLevel(&g, gzip.BestCompression)
	if err != nil {
		return nil, nil, err
	}
	if _, err := gw.Write(data); err != nil {
		return nil, nil, err
	}
	if err := gw.Close(); err != nil {
		return nil, nil, err
	}
	return b.Bytes(), g.Bytes(), nil
}

// rewriteCSSURLs points url() references at fingerprinted files. A
// reference is resolved against the stylesheet's directory, or against the
// assets root when it starts with "/" or "/assets/". References to other
// origins, data: URIs, fragments, and unknown files are left alone, and so
// is everything inside CSS strings and comments.
func rewriteCSSURLs(cssLogical string, data []byte, m *assets.Manifest) []byte {
	var out bytes.Buffer
	out.Grow(len(data))
	for i := 0; i < len(data); {
		c := data[i]
		switch {
		case c == '/' && i+1 < len(data) && data[i+1] == '*':
			n := len(data)
			if end := bytes.Index(data[i+2:], []byte("*/")); end >= 0 {
				n = i + 2 + end + 2
			}
			out.Write(data[i:n])
			i = n
		case c == '"' || c == '\'':
			n := skipCSSString(data, i)
			out.Write(data[i:n])
			i = n
		case c == '\\':
			n := min(i+2, len(data))
			out.Write(data[i:n])
			i = n
		case (i == 0 || !isCSSIdent(data[i-1])) && i+4 <= len(data) && bytes.EqualFold(data[i:i+4], []byte("url(")):
			if ref, n, ok := scanCSSURL(data, i+4); ok {
				if u, ok := resolveCSSRef(cssLogical, ref, m); ok {
					out.WriteString(`url(` + cssQuote(u) + `)`)
					i = n
					continue
				}
			}
			out.Write(data[i : i+4])
			i += 4
		default:
			out.WriteByte(c)
			i++
		}
	}
	return out.Bytes()
}

// cssQuote returns s as a double-quoted CSS string, escaping the quote,
// backslashes, and control characters.
func cssQuote(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, "\\%x ", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func isCSSIdent(c byte) bool {
	return c == '-' || c == '_' || c >= 0x80 || ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9')
}

func isCSSSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// skipCSSString returns the index just past the string that starts at i. An
// unescaped newline ends a CSS string without closing it.
func skipCSSString(data []byte, i int) int {
	q := data[i]
	for j := i + 1; j < len(data); j++ {
		switch data[j] {
		case '\\':
			j++
		case q:
			return j + 1
		case '\n':
			return j
		}
	}
	return len(data)
}

// scanCSSURL reads the argument of a url( that ends before start: a quoted
// string or an unquoted URL, then the closing parenthesis. References with
// escapes are not reported, so they are never rewritten.
func scanCSSURL(data []byte, start int) (ref string, end int, ok bool) {
	j := start
	for j < len(data) && isCSSSpace(data[j]) {
		j++
	}
	if j < len(data) && (data[j] == '"' || data[j] == '\'') {
		k := skipCSSString(data, j)
		if k-j < 2 || data[k-1] != data[j] {
			return "", 0, false
		}
		ref, j = string(data[j+1:k-1]), k
		if strings.ContainsRune(ref, '\\') {
			return "", 0, false
		}
	} else {
		k := j
		for k < len(data) && data[k] != ')' && !isCSSSpace(data[k]) && !strings.ContainsRune("\"'(\\", rune(data[k])) {
			k++
		}
		ref, j = string(data[j:k]), k
	}
	for j < len(data) && isCSSSpace(data[j]) {
		j++
	}
	if j >= len(data) || data[j] != ')' {
		return "", 0, false
	}
	return ref, j + 1, true
}

// resolveCSSRef returns the fingerprinted URL for a url() reference, or false
// to leave it alone. The reference is percent-decoded before it is matched
// against manifest names, which are file names.
func resolveCSSRef(cssLogical, ref string, m *assets.Manifest) (string, bool) {
	if ref == "" || strings.HasPrefix(ref, "#") || strings.HasPrefix(ref, "//") || strings.Contains(ref, ":") {
		return "", false
	}
	target, suffix := ref, ""
	if i := strings.IndexAny(target, "?#"); i >= 0 {
		target, suffix = target[:i], target[i:]
	}
	target, err := url.PathUnescape(target)
	if err != nil {
		return "", false
	}
	var logical string
	switch {
	case strings.HasPrefix(target, urlPrefix):
		logical = path.Clean(strings.TrimPrefix(target, urlPrefix))
	case strings.HasPrefix(target, "/"):
		logical = path.Clean(strings.TrimPrefix(target, "/"))
	default:
		logical = path.Join(path.Dir(cssLogical), target)
	}
	a, ok := m.Entries[logical]
	if !ok {
		return "", false
	}
	return a.URL + suffix, true
}

var validKind = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Emit implements Pipeline. The artifact is written to root/gen as
// <kind>.<sha8>.<ext>; identical bytes give the identical Asset.
func (p *Default) Emit(ctx context.Context, kind, ext string, data []byte) (assets.Asset, error) {
	return emit(ctx, p.root, &p.emitMu, kind, ext, data)
}

func emit(ctx context.Context, srcRoot string, mu *sync.Mutex, kind, ext string, data []byte) (assets.Asset, error) {
	if err := ctx.Err(); err != nil {
		return assets.Asset{}, err
	}
	ext = strings.TrimPrefix(ext, ".")
	if !validKind.MatchString(kind) || !validKind.MatchString(ext) {
		return assets.Asset{}, fmt.Errorf("pipeline: invalid artifact kind %q or extension %q", kind, ext)
	}
	sum := sha256.Sum256(data)
	logical := genDir + "/" + kind + "." + hex.EncodeToString(sum[:4]) + "." + ext

	mu.Lock()
	defer mu.Unlock()
	if err := os.MkdirAll(srcRoot, 0o755); err != nil {
		return assets.Asset{}, err
	}
	root, err := os.OpenRoot(srcRoot)
	if err != nil {
		return assets.Asset{}, err
	}
	defer root.Close()
	old, err := root.ReadFile(filepath.FromSlash(logical))
	switch {
	case err == nil:
		if !bytes.Equal(old, data) {
			return assets.Asset{}, fmt.Errorf("pipeline: %s exists with different content (hash prefix collision)", logical)
		}
	case errors.Is(err, fs.ErrNotExist):
		if err := writeAtomic(root, logical, data); err != nil {
			return assets.Asset{}, err
		}
	default:
		return assets.Asset{}, err
	}
	return assets.Asset{
		Logical:     logical,
		URL:         urlPrefix + logical,
		Integrity:   sri(data),
		ContentType: mime.TypeByExtension("." + ext),
	}, nil
}

// writeAtomic writes the slash-separated name inside root through a temp
// file and a rename, so readers never see a partial file.
func writeAtomic(root *os.Root, name string, data []byte) error {
	dir := path.Dir(name)
	if dir != "." {
		if err := root.MkdirAll(filepath.FromSlash(dir), 0o755); err != nil {
			return err
		}
	}
	tmp := filepath.FromSlash(path.Join(dir, ".tmp-"+path.Base(name)+"-"+rand.Text()))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = root.Rename(tmp, filepath.FromSlash(name))
	}
	if werr != nil {
		_ = root.Remove(tmp)
	}
	return werr
}
