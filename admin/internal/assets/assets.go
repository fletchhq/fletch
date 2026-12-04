// Package assets embeds the admin's stylesheet, script, and icon sprite and
// serves them under content-hashed names.
package assets

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"net/http"
	"strings"
)

//go:embed admin.css
var adminCSS []byte

//go:embed admin.js
var adminJS []byte

//go:embed icons.svg
var iconsSVG string

// File is one served asset.
type File struct {
	Name        string
	ContentType string
	Body        []byte
}

// Hashed returns a file named base.<hash>.ext.
func Hashed(base, ext, contentType string, body []byte) File {
	sum := sha256.Sum256(body)
	return File{Name: base + "." + hex.EncodeToString(sum[:5]) + "." + ext, ContentType: contentType, Body: body}
}

// CSS is admin.css.
func CSS() File { return Hashed("admin", "css", "text/css; charset=utf-8", adminCSS) }

// JS is admin.js.
func JS() File { return Hashed("admin", "js", "text/javascript; charset=utf-8", adminJS) }

// Sprite returns the inline SVG sprite, with extra symbols added before
// the closing tag.
func Sprite(extra string) string {
	if extra == "" {
		return iconsSVG
	}
	i := strings.LastIndex(iconsSVG, "</svg>")
	return iconsSVG[:i] + extra + iconsSVG[i:]
}

// Server serves a fixed set of files by name with immutable caching.
type Server map[string]File

// Add registers f.
func (s Server) Add(f File) { s[f.Name] = f }

func (s Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]
	f, ok := s[name]
	if !ok || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		http.NotFound(w, r)
		return
	}
	h := w.Header()
	h.Set("Content-Type", f.ContentType)
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	h.Set("X-Content-Type-Options", "nosniff")
	if r.Method == http.MethodHead {
		return
	}
	w.Write(f.Body)
}
