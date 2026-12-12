package fletch

import (
	"fmt"
	"io/fs"
	"net/http"
	"reflect"
	"strings"
	"unicode"
)

// WithPublicFile serves one regular file at an exact GET and HEAD path,
// including aliases below /assets/. It is public across hosts, even when
// WithAssetsHandler checks hosts. Use a Host route for host-specific files.
// New panics on invalid names, nil files or conflicting paths.
func WithPublicFile(path string, files fs.FS, name string) Option {
	return func(a *App) { a.public = append(a.public, publicFile{path: path, files: files, name: name}) }
}

// WithPublicFS serves regular files relative to prefix across hosts, without
// directory listings or dotfiles. Supply a curated, concurrent-safe FS such as
// embed.FS. os.DirFS alone does not prevent symlinks escaping its root.
// New panics on nil files or an invalid, root, reserved or conflicting prefix.
func WithPublicFS(prefix string, files fs.FS) Option {
	return func(a *App) {
		a.public = append(a.public, publicFile{path: strings.TrimSuffix(prefix, "/"), files: files, subtree: true})
	}
}

// WithAssetsHandler replaces the /assets/ mount, not the WithAssets resolver.
// The handler receives the original path and must enforce any host restrictions.
// New panics on a nil or repeated handler.
func WithAssetsHandler(h http.Handler) Option {
	return func(a *App) {
		if nilPublicSource(h) || a.assetsHandler != nil {
			panic("fletch: WithAssetsHandler: nil or duplicate handler")
		}
		a.assetsHandler = h
	}
}

func nilPublicSource(source any) bool {
	v := reflect.ValueOf(source)
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Chan, reflect.Func, reflect.Map, reflect.Pointer, reflect.Slice:
		return v.IsNil()
	}
	return false
}

type publicFile struct {
	path    string
	files   fs.FS
	name    string
	subtree bool
}

func validPublicName(name string) bool {
	return fs.ValidPath(name) && !strings.ContainsAny(name, "\\\x00") && !strings.HasPrefix(name, ".") && !strings.Contains(name, "/.")
}

func pathsOverlap(a, b string) bool {
	a, b = strings.TrimSuffix(a, "/"), strings.TrimSuffix(b, "/")
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func (a *App) publicConflict(path string) bool {
	for _, p := range a.public {
		if pathsOverlap(p.path, path) {
			return true
		}
	}
	return false
}

func (a *App) mountPublic() {
	for _, r := range a.router.RouteTable() {
		if r.Host != "" || r.Kind == "mount" && r.Path == "/" {
			continue
		}
		if r.Kind == "mount" && (r.Path == "/assets/" || a.assetsHandler != nil && pathsOverlap(r.Path, "/assets")) {
			panic("fletch: conflicting /assets/ mount; use WithAssetsHandler")
		}
		if (r.Kind == "mount" || r.Name == "fletch.metrics") && a.publicConflict(r.Path) {
			panic("fletch: public path conflicts with " + r.Path)
		}
	}
	for i, p := range a.public {
		rel, absolute := strings.CutPrefix(p.path, "/")
		if !absolute || !validPublicName(rel) || strings.ContainsAny(rel, "{}:*%?#") ||
			strings.IndexFunc(rel, unicode.IsControl) >= 0 || strings.IndexFunc(rel, unicode.IsSpace) >= 0 {
			panic(fmt.Sprintf("fletch: invalid public path %q", p.path))
		}
		if nilPublicSource(p.files) || !p.subtree && !validPublicName(p.name) {
			panic("fletch: invalid file source for " + p.path)
		}
		if adminInfraPath(p.path) && (p.subtree || !strings.HasPrefix(p.path, "/assets/")) {
			panic("fletch: reserved public path " + p.path)
		}
		for _, other := range a.public[:i] {
			if pathsOverlap(p.path, other.path) {
				panic("fletch: conflicting public paths " + p.path + " and " + other.path)
			}
		}
		if p.subtree {
			a.router.Mount(p.path, p)
		} else {
			a.router.Handle(http.MethodGet, p.path, p)
			a.router.Handle(http.MethodHead, p.path, p)
		}
	}
	h := a.assetsHandler
	if h == nil {
		h = a.assets.Handler()
	}
	a.router.Mount("/assets/", h)
}

func (p publicFile) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	name := p.name
	if p.subtree {
		var ok bool
		name, ok = strings.CutPrefix(r.URL.Path, p.path+"/")
		if !ok || !validPublicName(name) {
			http.NotFound(w, r)
			return
		}
	}
	// URL.Path is already decoded. Do not turn an escaped slash into a directory boundary.
	if strings.Contains(strings.ToLower(r.URL.RawPath), "%2f") {
		http.NotFound(w, r)
		return
	}
	info, err := fs.Stat(p.files, name)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	http.ServeFileFS(w, r, p.files, name)
}
