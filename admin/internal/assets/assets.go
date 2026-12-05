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

// Latin subsets of the Inter and JetBrains Mono variable fonts, from
// Fontsource 5.3.0 (SIL OFL 1.1; see fonts/OFL-*.txt).
var (
	//go:embed fonts/inter-latin-wght.woff2
	interWoff2 []byte
	//go:embed fonts/jetbrains-mono-latin-wght.woff2
	monoWoff2 []byte
)

const latinRange = "U+0000-00FF,U+0131,U+0152-0153,U+02BB-02BC,U+02C6,U+02DA,U+02DC,U+0304,U+0308,U+0329,U+2000-206F,U+20AC,U+2122,U+2191,U+2193,U+2212,U+2215,U+FEFF,U+FFFD"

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

// Fonts are the font files the stylesheet loads.
func Fonts() []File {
	return []File{
		Hashed("inter-latin", "woff2", "font/woff2", interWoff2),
		Hashed("jetbrains-mono-latin", "woff2", "font/woff2", monoWoff2),
	}
}

// CSS is admin.css after @font-face rules for Fonts. The font URLs are
// relative, so they resolve next to the stylesheet under 'self'.
func CSS() File {
	fonts := Fonts()
	var b strings.Builder
	for i, family := range []string{"Inter", "JetBrains Mono"} {
		b.WriteString("@font-face { font-family: \"" + family + "\"; font-style: normal; font-weight: 100 900; font-display: swap; src: url(\"" + fonts[i].Name + "\") format(\"woff2\"); unicode-range: " + latinRange + "; }\n")
	}
	b.Write(adminCSS)
	return Hashed("admin", "css", "text/css; charset=utf-8", []byte(b.String()))
}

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
	_, _ = w.Write(f.Body)
}
