package pipeline

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"mime"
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
}

// Option configures New.
type Option func(*config)

// WithTransformers adds app transformers. They are tried in order, before
// the defaults.
func WithTransformers(ts ...Transformer) Option {
	return func(c *config) { c.transformers = append(c.transformers, ts...) }
}

// WithDevDir sets where dev builds are written. Default: .fletch/dev/assets.
func WithDevDir(dir string) Option { return func(c *config) { c.devDir = dir } }

// Default is the default Pipeline: Tailwind for CSS, esbuild for entry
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
	ts := append(cfg.transformers, Tailwind(root), ESBuild(root), Copy())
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
	src := os.DirFS(p.root)
	outputs := map[string]File{}
	for _, logical := range logicals {
		t := p.pick(logical)
		if t == nil {
			continue
		}
		out, err := t.Transform(ctx, Input{Logical: logical, Src: src, Mode: Prod})
		if err != nil {
			return nil, fmt.Errorf("pipeline: %s (%s): %w", logical, t.Name(), err)
		}
		for _, f := range out.Files {
			f.Path = path.Clean(filepath.ToSlash(f.Path))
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
		m.Entries[f.Path] = assets.Asset{Logical: f.Path, URL: urlPrefix + finalName, Integrity: integrity, ContentType: contentType(f)}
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
	if err := p.addGenerated(add); err != nil {
		return nil, err
	}
	for _, name := range css {
		f := outputs[name]
		f.Data = rewriteCSSURLs(f.Path, f.Data, m)
		add(f, fingerprint(f.Path, f.Data))
	}

	for _, b := range files {
		if err := writeBuilt(dst, b); err != nil {
			return nil, err
		}
	}
	mj, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFile(filepath.Join(dst, assets.ManifestFile), mj); err != nil {
		return nil, err
	}
	return m, nil
}

// addGenerated adds the content-addressed artifacts in gen/ under their own
// names: they are already fingerprinted.
func (p *Default) addGenerated(add func(File, string)) error {
	entries, err := os.ReadDir(filepath.Join(p.root, genDir))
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
		data, err := os.ReadFile(filepath.Join(p.root, genDir, e.Name()))
		if err != nil {
			return err
		}
		logical := genDir + "/" + e.Name()
		add(File{Path: logical, Data: data}, logical)
	}
	return nil
}

func writeBuilt(dst string, b built) error {
	name := filepath.Join(dst, filepath.FromSlash(b.finalName))
	if err := writeFile(name, b.file.Data); err != nil {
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
		if err := writeFile(name+".br", br); err != nil {
			return err
		}
	}
	if len(gz) < len(b.file.Data) {
		if err := writeFile(name+".gz", gz); err != nil {
			return err
		}
	}
	return nil
}

func writeFile(name string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	return os.WriteFile(name, data, 0o644)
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

var cssURL = regexp.MustCompile(`url\(\s*(?:"([^"]*)"|'([^']*)'|([^'")\s]+))\s*\)`)

// rewriteCSSURLs points url() references at fingerprinted files. A
// reference is resolved against the stylesheet's directory, or against the
// assets root when it starts with "/" or "/assets/". References to other
// origins, data: URIs, fragments, and unknown files are left alone.
func rewriteCSSURLs(cssLogical string, data []byte, m *assets.Manifest) []byte {
	return cssURL.ReplaceAllFunc(data, func(match []byte) []byte {
		sub := cssURL.FindSubmatch(match)
		ref := string(sub[1]) + string(sub[2]) + string(sub[3])
		if ref == "" || strings.HasPrefix(ref, "#") || strings.HasPrefix(ref, "//") || strings.Contains(ref, ":") {
			return match
		}
		target, suffix := ref, ""
		if i := strings.IndexAny(target, "?#"); i >= 0 {
			target, suffix = target[:i], target[i:]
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
			return match
		}
		return []byte(`url("` + a.URL + suffix + `")`)
	})
}

var validKind = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// Emit implements Pipeline. The artifact is written to root/gen as
// <kind>.<sha8>.<ext>; identical bytes give the identical Asset.
func (p *Default) Emit(ctx context.Context, kind, ext string, data []byte) (assets.Asset, error) {
	if err := ctx.Err(); err != nil {
		return assets.Asset{}, err
	}
	ext = strings.TrimPrefix(ext, ".")
	if !validKind.MatchString(kind) || !validKind.MatchString(ext) {
		return assets.Asset{}, fmt.Errorf("pipeline: invalid artifact kind %q or extension %q", kind, ext)
	}
	sum := sha256.Sum256(data)
	name := kind + "." + hex.EncodeToString(sum[:4]) + "." + ext
	logical := genDir + "/" + name
	full := filepath.Join(p.root, genDir, name)

	p.emitMu.Lock()
	defer p.emitMu.Unlock()
	if old, err := os.ReadFile(full); err == nil {
		if !bytes.Equal(old, data) {
			return assets.Asset{}, fmt.Errorf("pipeline: %s exists with different content (hash prefix collision)", logical)
		}
	} else if err := writeAtomic(full, data); err != nil {
		return assets.Asset{}, err
	}
	return assets.Asset{
		Logical:     logical,
		URL:         urlPrefix + logical,
		Integrity:   sri(data),
		ContentType: mime.TypeByExtension("." + ext),
	}, nil
}

func writeAtomic(name string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(name), ".tmp-"+filepath.Base(name)+"-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), name)
	}
	if werr != nil {
		os.Remove(tmp.Name())
	}
	return werr
}
