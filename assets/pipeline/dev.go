package pipeline

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// logical maps a changed path to its name under root. A relative path is
// taken as relative to root unless it already starts with root.
func (p *Default) logical(changed string) (string, bool) {
	name := changed
	if filepath.IsAbs(changed) {
		absRoot, err := filepath.Abs(p.root)
		if err != nil {
			return "", false
		}
		rel, err := filepath.Rel(absRoot, changed)
		if err != nil {
			return "", false
		}
		name = rel
	} else if rel, err := filepath.Rel(p.root, changed); err == nil && !strings.HasPrefix(rel, "..") {
		name = rel
	}
	name = filepath.ToSlash(filepath.Clean(name))
	if name == "." || strings.HasPrefix(name, "../") || name == ".." || !fs.ValidPath(name) {
		return "", false
	}
	return name, true
}

// Changed implements Pipeline. CSS changes, and .crest changes that
// Tailwind scans for classes, rebuild every stylesheet and ask for a CSS
// swap; a JS module rebuilds the entry points that import it; a removed
// file asks for a full rebuild; anything else asks for a reload.
func (p *Default) Changed(ctx context.Context, paths []string) ([]DevEvent, error) {
	p.devMu.Lock()
	defer p.devMu.Unlock()
	var cssChanged, full bool
	var reload []string
	for _, changed := range paths {
		logical, inside := p.logical(changed)
		if !inside {
			if strings.EqualFold(filepath.Ext(changed), ".crest") {
				cssChanged = true
			}
			continue
		}
		if _, err := os.Stat(filepath.Join(p.root, filepath.FromSlash(logical))); err != nil {
			full = true
			continue
		}
		if path.Ext(logical) == ".css" {
			cssChanged = true
			continue
		}
		rebuilt, err := p.rebuildAffected(ctx, logical)
		if err != nil {
			return nil, err
		}
		if len(rebuilt) == 0 {
			rebuilt = []string{logical}
		}
		for _, r := range rebuilt {
			if !slices.Contains(reload, r) {
				reload = append(reload, r)
			}
		}
	}
	var events []DevEvent
	if cssChanged {
		css, err := p.rebuildCSS(ctx)
		if err != nil {
			return nil, err
		}
		events = append(events, DevEvent{Kind: DevCSS, Paths: css})
	}
	if len(reload) > 0 {
		events = append(events, DevEvent{Kind: DevReload, Paths: reload})
	}
	if full {
		events = append(events, DevEvent{Kind: DevFull})
	}
	return events, nil
}

func (p *Default) rebuildCSS(ctx context.Context) ([]string, error) {
	logicals, err := p.sources()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, l := range logicals {
		if path.Ext(l) != ".css" {
			continue
		}
		files, err := p.devBuild(ctx, l)
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
	}
	return out, nil
}

// rebuildAffected rebuilds logical itself when a transformer builds it, and
// every entry point that read it last time.
func (p *Default) rebuildAffected(ctx context.Context, logical string) ([]string, error) {
	var entries []string
	if t := p.pick(logical); t != nil && t.Name() != "copy" {
		entries = append(entries, logical)
	}
	for entry, deps := range p.devDeps {
		if entry != logical && slices.Contains(deps, logical) {
			entries = append(entries, entry)
		}
	}
	slices.Sort(entries)
	var out []string
	for _, e := range entries {
		files, err := p.devBuild(ctx, e)
		if err != nil {
			return nil, err
		}
		out = append(out, files...)
	}
	return out, nil
}

// devBuild transforms one source in Dev mode into the dev directory and
// returns the logical names it wrote. Callers hold devMu.
func (p *Default) devBuild(ctx context.Context, logical string) ([]string, error) {
	t := p.pick(logical)
	if t == nil {
		return nil, nil
	}
	src, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	out, err := t.Transform(ctx, Input{Logical: logical, Src: src.FS(), Mode: Dev})
	if err != nil {
		return nil, fmt.Errorf("pipeline: %s (%s): %w", logical, t.Name(), err)
	}
	p.devDeps[logical] = out.Deps
	if err := os.MkdirAll(p.devDir, 0o755); err != nil {
		return nil, err
	}
	dst, err := os.OpenRoot(p.devDir)
	if err != nil {
		return nil, err
	}
	defer dst.Close()
	var names []string
	for _, f := range out.Files {
		name, err := outputPath(f.Path)
		if err != nil {
			return nil, fmt.Errorf("pipeline: %s (%s): %w", logical, t.Name(), err)
		}
		if err := writeAtomic(dst, name, f.Data); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

var jsSourceExts = []string{".ts", ".tsx", ".jsx", ".mjs", ".js"}

// sourcesFor lists the sources that may build the output name: the name
// itself, and for js/x.js the TypeScript and JSX entry points.
func sourcesFor(name string) []string {
	out := []string{name}
	if strings.HasPrefix(name, "js/") && path.Ext(name) == ".js" {
		base := strings.TrimSuffix(name, ".js")
		for _, ext := range jsSourceExts {
			if base+ext != name {
				out = append(out, base+ext)
			}
		}
	}
	return out
}

// DevHandler implements Pipeline. It serves /assets/<name> from the dev
// build directory, building it on first request when a transformer
// produces it, and otherwise the source file itself. Nothing is cached by
// the browser.
func (p *Default) DevHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		name, ok := strings.CutPrefix(req.URL.Path, urlPrefix)
		if !ok || !fs.ValidPath(name) || name == "." || strings.HasPrefix(path.Base(name), ".") {
			http.NotFound(w, req)
			return
		}
		f, err := p.openDev(req.Context(), name)
		if errors.Is(err, fs.ErrNotExist) {
			http.NotFound(w, req)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer f.Close()
		w.Header().Set("Cache-Control", "no-cache")
		http.ServeContent(w, req, name, time.Time{}, f)
	})
}

func (p *Default) openDev(ctx context.Context, name string) (*os.File, error) {
	if f, err := openIn(p.devDir, name); err == nil {
		return f, nil
	}
	p.devMu.Lock()
	for _, src := range sourcesFor(name) {
		if _, err := os.Stat(filepath.Join(p.root, filepath.FromSlash(src))); err != nil {
			continue
		}
		if t := p.pick(src); t == nil || t.Name() == "copy" {
			continue
		}
		if _, err := p.devBuild(ctx, src); err != nil {
			p.devMu.Unlock()
			return nil, err
		}
		break
	}
	p.devMu.Unlock()
	if f, err := openIn(p.devDir, name); err == nil {
		return f, nil
	}
	return openIn(p.root, name)
}

// openIn opens name inside dir without following symlinks out of it.
func openIn(dir, name string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	if st, err := f.Stat(); err != nil || st.IsDir() {
		f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}
