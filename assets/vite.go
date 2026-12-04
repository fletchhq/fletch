package assets

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io/fs"
	"net/http"
	"net/http/httputil"
	"net/url"
	"path"
	"strings"
	"sync"
)

// ViteManifestFile is the copy of Vite's own manifest that the Vite build
// half writes next to manifest.json. Vite's original lives under .vite/,
// which //go:embed skips.
const ViteManifestFile = "vite-manifest.json"

// ViteRoot names the Vite project directory, such as "web". The CLI reads
// it from Describe to run the matching build half there.
func ViteRoot(dir string) Option { return func(c *config) { c.viteRoot = dir } }

// ViteManifest sets the Vite build output: the files, manifest.json, and
// vite-manifest.json as the Vite build half writes them, usually an
// embed.FS.
func ViteManifest(fsys fs.FS) Option { return func(c *config) { c.viteFS = fsys } }

// ViteDevServer switches Vite to dev mode: URLs point at the Vite dev server
// at baseURL, such as "http://localhost:5173", and /assets/* is proxied to
// it. An empty baseURL leaves prod mode on.
func ViteDevServer(baseURL string) Option {
	return func(c *config) { c.devServer = strings.TrimRight(baseURL, "/") }
}

// ViteRuntime names the package manager that runs Vite for the CLI's dev
// server and build: "npm", "pnpm", or "bun". The default, "", picks one
// from the lockfile in the Vite root. The CLI reads it from Describe.
func ViteRuntime(name string) Option { return func(c *config) { c.runtime = name } }

// ViteResolver is the Resolver for apps whose front end is a Vite project.
type ViteResolver struct {
	cfg  config
	opts []Option

	once   sync.Once
	files  *FSResolver
	chunks map[string]viteChunk
	err    error

	proxyOnce sync.Once
	proxy     http.Handler
}

type viteChunk struct {
	File    string   `json:"file"`
	CSS     []string `json:"css"`
	Imports []string `json:"imports"`
}

var _ Resolver = (*ViteResolver)(nil)

// Vite returns the runtime half of the Vite pipeline. In prod it reads the
// build output from ViteManifest on first use; with ViteDevServer it
// resolves every logical name, a path relative to the Vite root such as
// "src/main.ts", against the dev server.
func Vite(opts ...Option) *ViteResolver {
	r := &ViteResolver{opts: opts}
	for _, o := range opts {
		o(&r.cfg)
	}
	return r
}

func (r *ViteResolver) dev() bool { return r.cfg.devServer != "" }

func (r *ViteResolver) load() error {
	r.once.Do(func() {
		if r.cfg.viteFS == nil {
			r.err = fmt.Errorf("assets: vite: no build output; pass assets.ViteManifest or assets.ViteDevServer")
			return
		}
		m, err := ReadManifest(r.cfg.viteFS)
		if err != nil {
			r.err = err
			return
		}
		b, err := fs.ReadFile(r.cfg.viteFS, ViteManifestFile)
		if err != nil {
			r.err = fmt.Errorf("assets: vite: %w", err)
			return
		}
		if err := json.Unmarshal(b, &r.chunks); err != nil {
			r.err = fmt.Errorf("assets: vite: %s: %w", ViteManifestFile, err)
			return
		}
		r.files = NewFSResolver(r.cfg.viteFS, m, r.opts...)
	})
	return r.err
}

// Resolve implements Resolver.
func (r *ViteResolver) Resolve(ctx context.Context, logical string) (Asset, error) {
	if r.dev() {
		if !fs.ValidPath(logical) || logical == "." {
			return Asset{}, fmt.Errorf("%w: %q", ErrUnknownAsset, logical)
		}
		return Asset{Logical: logical, URL: r.cfg.devServer + "/" + escapeURLPath(logical)}, nil
	}
	if err := r.load(); err != nil {
		return Asset{}, err
	}
	return r.files.Resolve(ctx, logical)
}

func escapeURLPath(name string) string {
	parts := strings.Split(name, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// Handler implements Resolver. In dev it proxies /assets/* to the dev
// server.
func (r *ViteResolver) Handler() http.Handler {
	if r.dev() {
		r.proxyOnce.Do(func() { r.proxy = devProxy(r.cfg.devServer) })
		return r.proxy
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := r.load(); err != nil {
			http.Error(w, "assets: build output unavailable", http.StatusInternalServerError)
			return
		}
		r.files.Handler().ServeHTTP(w, req)
	})
}

func devProxy(baseURL string) http.Handler {
	target, err := url.Parse(baseURL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "assets: vite: invalid dev server URL", http.StatusBadGateway)
		})
	}
	return &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) { pr.SetURL(target) }}
}

// Describe implements Resolver.
func (r *ViteResolver) Describe() Description {
	d := Description{Provider: "vite", Settings: map[string]string{}, CDN: redactCDN(r.cfg.cdn)}
	if r.cfg.viteRoot != "" {
		d.Settings["root"] = r.cfg.viteRoot
	}
	if r.cfg.runtime != "" {
		d.Settings["runtime"] = r.cfg.runtime
	}
	if r.dev() {
		d.Settings["mode"] = "dev"
		d.Settings["dev_server"] = redactCDN(r.cfg.devServer)
		return d
	}
	d.Settings["mode"] = "prod"
	d.Precompress = []string{"br", "gz"}
	if err := r.load(); err != nil {
		d.Settings["manifest"] = "unavailable"
		return d
	}
	fd := r.files.Describe()
	d.SRI, d.ManifestEntries = fd.SRI, fd.ManifestEntries
	return d
}

// ClientTag returns the script element that loads @vite/client for HMR in
// dev, and nothing in prod.
func (r *ViteResolver) ClientTag() Tag {
	if !r.dev() {
		return ""
	}
	return Tag(`<script type="module" src="` + html.EscapeString(r.cfg.devServer+"/@vite/client") + `"></script>`)
}

// Tags returns the markup that loads a Vite entry point, named by its path
// relative to the Vite root, such as "src/main.ts". In prod that is a
// stylesheet link for each CSS file the entry needs, a modulepreload link
// for each chunk it imports, and the entry's own script or stylesheet, all
// with integrity. In dev it is the @vite/client script and the entry from
// the dev server.
func (r *ViteResolver) Tags(ctx context.Context, entry string) (Tag, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if r.dev() {
		a, err := r.Resolve(ctx, entry)
		if err != nil {
			return "", err
		}
		return r.ClientTag() + "\n" + Tag(entryTag(a, false)), nil
	}
	if err := r.load(); err != nil {
		return "", err
	}
	root, ok := r.chunks[entry]
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownAsset, entry)
	}
	var css, preload []string
	seenCSS := map[string]bool{}
	seenChunk := map[string]bool{entry: true}
	var walk func(c viteChunk)
	walk = func(c viteChunk) {
		for _, f := range c.CSS {
			if !seenCSS[f] {
				seenCSS[f] = true
				css = append(css, f)
			}
		}
		for _, key := range c.Imports {
			if seenChunk[key] {
				continue
			}
			seenChunk[key] = true
			imp, ok := r.chunks[key]
			if !ok {
				continue
			}
			preload = append(preload, imp.File)
			walk(imp)
		}
	}
	walk(root)

	cross := r.cfg.cdn != ""
	var out []string
	for _, f := range css {
		a, err := r.builtFile(ctx, f)
		if err != nil {
			return "", err
		}
		out = append(out, linkTag("stylesheet", a, cross))
	}
	for _, f := range preload {
		a, err := r.builtFile(ctx, f)
		if err != nil {
			return "", err
		}
		out = append(out, linkTag("modulepreload", a, cross))
	}
	a, err := r.builtFile(ctx, root.File)
	if err != nil {
		return "", err
	}
	out = append(out, entryTag(a, cross))
	return Tag(strings.Join(out, "\n")), nil
}

func (r *ViteResolver) builtFile(ctx context.Context, file string) (Asset, error) {
	a, err := r.files.Resolve(ctx, file)
	if err != nil {
		return Asset{}, fmt.Errorf("assets: vite: %s is in %s but not in %s: %w", file, ViteManifestFile, ManifestFile, err)
	}
	return a, nil
}

func entryTag(a Asset, crossOrigin bool) string {
	if path.Ext(a.Logical) == ".css" {
		return linkTag("stylesheet", a, crossOrigin)
	}
	var b strings.Builder
	b.WriteString(`<script type="module" src="` + html.EscapeString(a.URL) + `"`)
	writeIntegrity(&b, a, crossOrigin)
	b.WriteString("></script>")
	return b.String()
}
