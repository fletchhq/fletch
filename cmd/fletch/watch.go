package main

import (
	"crypto/sha256"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/fletchhq/fletch/router/jsongen"
)

type fileStamp struct {
	size int64
	mod  time.Time
	sum  [sha256.Size]byte
}

// watcher finds changed files by polling: a walk compares size and mtime,
// and a changed stamp is confirmed by content hash, so a touch or an editor
// rewriting the same bytes is not a change. It needs no CGO and no OS
// notification API.
type watcher struct {
	root  string
	files map[string]fileStamp
}

func newWatcher(root string) *watcher {
	w := &watcher{root: root}
	w.files, _ = w.walk(nil)
	return w
}

// watchedFile reports whether rel, a slash path under the app root, can
// affect the dev app: Go sources, templates, go.mod and go.sum,
// assets, and content files. Generated _crest.go, _bind.go, and fletch_json.go files, tests,
// and plugin artifacts in assets/gen are written by the build itself.
func watchedFile(rel string) bool {
	switch {
	case rel == "go.mod", rel == "go.sum":
		return true
	case strings.HasPrefix(rel, "assets/gen/"), strings.HasPrefix(rel, "resources/gen/"):
		return false
	case strings.HasPrefix(rel, "assets/"), strings.HasPrefix(rel, "resources/"), isContentFile(rel):
		return true
	case strings.HasSuffix(rel, ".crest"):
		return true
	case strings.HasSuffix(rel, ".go"):
		return !strings.HasSuffix(rel, "_test.go") && !strings.HasSuffix(rel, "_crest.go") && !strings.HasSuffix(rel, "_bind.go") && path.Base(rel) != jsongen.FileName
	}
	return false
}

// isContentFile reports whether rel, a slash path under the app root, is a
// content file: anything under content/. A change to one reloads the browser
// without rebuilding the app.
func isContentFile(rel string) bool { return strings.HasPrefix(rel, "content/") }

// scan returns the paths, relative to the root, that were added, removed,
// or changed since the last scan.
func (w *watcher) scan() []string {
	next, changed := w.walk(w.files)
	for p := range w.files {
		if _, ok := next[p]; !ok {
			changed = append(changed, p)
		}
	}
	w.files = next
	slices.Sort(changed)
	return changed
}

func (w *watcher) walk(prev map[string]fileStamp) (map[string]fileStamp, []string) {
	next := map[string]fileStamp{}
	var changed []string
	_ = filepath.WalkDir(w.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		rel, rerr := filepath.Rel(w.root, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if skipDir(w.root, p, d) || rel == "data" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || !watchedFile(rel) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		st := fileStamp{size: info.Size(), mod: info.ModTime()}
		old, seen := prev[rel]
		if seen && old.size == st.size && old.mod.Equal(st.mod) {
			next[rel] = old
			return nil
		}
		sum, err := hashFile(p)
		if err != nil {
			return nil
		}
		st.sum = sum
		next[rel] = st
		if prev != nil && (!seen || old.sum != sum) {
			changed = append(changed, rel)
		}
		return nil
	})
	return next, changed
}

func hashFile(p string) ([sha256.Size]byte, error) {
	var sum [sha256.Size]byte
	f, err := os.Open(p)
	if err != nil {
		return sum, err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, err
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}
