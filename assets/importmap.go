package assets

import (
	"context"
	"encoding/json"
	"html"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Tag is trusted HTML markup. It has crest.Component's Render method, so a
// layout can render it in place.
type Tag string

// Render writes the markup unchanged.
func (t Tag) Render(_ context.Context, w io.Writer) error {
	_, err := io.WriteString(w, string(t))
	return err
}

// ImportMapResolver is the zero-build Resolver: every ES module is a
// fingerprinted file of its own, and the page maps bare specifiers to those
// files with an import map instead of bundling them.
type ImportMapResolver struct {
	fsys fs.FS
	opts []Option
	cfg  config

	once    sync.Once
	files   *FSResolver
	modules []importModule
	err     error
}

type importModule struct {
	specifier string
	asset     Asset
}

var _ Resolver = (*ImportMapResolver)(nil)

// ImportMap returns an import map Resolver over the build output in fsys:
// the fingerprinted files and manifest.json. The manifest is read on first
// use. Each .js or .mjs entry becomes a module whose specifier is its
// logical name without the extension and without a leading "js/", so
// "js/controllers/hello.js" is imported as "controllers/hello".
func ImportMap(fsys fs.FS, opts ...Option) *ImportMapResolver {
	r := &ImportMapResolver{fsys: fsys, opts: opts}
	for _, o := range opts {
		o(&r.cfg)
	}
	return r
}

func (r *ImportMapResolver) load() error {
	r.once.Do(func() {
		m, err := ReadManifest(r.fsys)
		if err != nil {
			r.err = err
			return
		}
		r.files = NewFSResolver(r.fsys, m, r.opts...)
		logicals := make([]string, 0, len(m.Entries))
		for logical := range m.Entries {
			logicals = append(logicals, logical)
		}
		sort.Strings(logicals)
		seen := map[string]bool{}
		for _, logical := range logicals {
			ext := path.Ext(logical)
			if ext != ".js" && ext != ".mjs" {
				continue
			}
			spec := strings.TrimPrefix(strings.TrimSuffix(logical, ext), "js/")
			if seen[spec] {
				continue
			}
			seen[spec] = true
			a, _ := r.files.Resolve(context.Background(), logical)
			r.modules = append(r.modules, importModule{specifier: spec, asset: a})
		}
		sort.Slice(r.modules, func(i, j int) bool { return r.modules[i].specifier < r.modules[j].specifier })
	})
	return r.err
}

// Resolve implements Resolver.
func (r *ImportMapResolver) Resolve(ctx context.Context, logical string) (Asset, error) {
	if err := r.load(); err != nil {
		return Asset{}, err
	}
	return r.files.Resolve(ctx, logical)
}

// Handler implements Resolver.
func (r *ImportMapResolver) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := r.load(); err != nil {
			http.Error(w, "assets: build output unavailable", http.StatusInternalServerError)
			return
		}
		r.files.Handler().ServeHTTP(w, req)
	})
}

// Describe implements Resolver.
func (r *ImportMapResolver) Describe() Description {
	d := Description{Provider: "importmap", CDN: redactCDN(r.cfg.cdn), Precompress: []string{"br", "gz"}}
	if err := r.load(); err != nil {
		d.Settings = map[string]string{"manifest": "unavailable"}
		return d
	}
	fd := r.files.Describe()
	d.SRI, d.ManifestEntries = fd.SRI, fd.ManifestEntries
	d.Settings = map[string]string{"modules": strconv.Itoa(len(r.modules))}
	return d
}

// ImportMapTag returns the <script type="importmap"> element that maps each
// module specifier to its fingerprinted URL, with the modules' integrity
// metadata, followed by a modulepreload link per module.
func (r *ImportMapResolver) ImportMapTag(ctx context.Context) (Tag, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := r.load(); err != nil {
		return "", err
	}
	var doc struct {
		Imports   map[string]string `json:"imports"`
		Integrity map[string]string `json:"integrity,omitempty"`
	}
	doc.Imports = make(map[string]string, len(r.modules))
	for _, m := range r.modules {
		doc.Imports[m.specifier] = m.asset.URL
		if m.asset.Integrity != "" {
			if doc.Integrity == nil {
				doc.Integrity = map[string]string{}
			}
			doc.Integrity[m.asset.URL] = m.asset.Integrity
		}
	}
	// json.Marshal escapes <, >, and &, so no value can close the script element.
	b, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	out.WriteString(`<script type="importmap">`)
	out.Write(b)
	out.WriteString(`</script>`)
	for _, m := range r.modules {
		out.WriteString("\n")
		out.WriteString(linkTag("modulepreload", m.asset, r.cfg.cdn != ""))
	}
	return Tag(out.String()), nil
}

// ImportMapHTML returns the markup of ImportMapTag as a string.
func (r *ImportMapResolver) ImportMapHTML() (string, error) {
	t, err := r.ImportMapTag(context.Background())
	return string(t), err
}

// linkTag returns a <link> element for a, with its integrity when known.
// Cross-origin URLs need crossorigin for the browser to check integrity.
func linkTag(rel string, a Asset, crossOrigin bool) string {
	var b strings.Builder
	b.WriteString(`<link rel="` + rel + `" href="` + html.EscapeString(a.URL) + `"`)
	writeIntegrity(&b, a, crossOrigin)
	b.WriteString(">")
	return b.String()
}

func writeIntegrity(b *strings.Builder, a Asset, crossOrigin bool) {
	if a.Integrity != "" {
		b.WriteString(` integrity="` + html.EscapeString(a.Integrity) + `"`)
	}
	if crossOrigin {
		b.WriteString(` crossorigin="anonymous"`)
	}
}
