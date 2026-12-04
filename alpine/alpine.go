// Package alpine serves Alpine.js 3 and the $fletch plugin, which connects
// Alpine components to the nearest Live root. It depends only on the
// standard library. The scripts are linked only into programs that call
// New, so an app that does not opt in carries none of them.
//
// The default build is @alpinejs/csp: it evaluates directives without eval,
// so it runs under a strict script-src 'self' 'nonce-...' policy. Standard()
// also serves the standard alpinejs build, which accepts any inline
// JavaScript expression but needs 'unsafe-eval' in script-src.
//
// Alpine.js is (c) 2019-2025 Caleb Porzio and contributors, MIT licensed;
// see dist/LICENSE.md. The files in dist are the unmodified cdn.min.js of
// alpinejs and @alpinejs/csp at Version.
package alpine

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"html"
	"net/http"
	"time"
)

// Version is the Alpine.js release of both embedded builds.
const Version = "3.17.6"

// Prefix is the URL path every script of a Bundle is served under.
const Prefix = "/_fletch/alpine/"

// Mode selects an Alpine build.
type Mode string

const (
	// ModeCSP is @alpinejs/csp, the default.
	ModeCSP Mode = "csp"
	// ModeStandard is alpinejs, which needs 'unsafe-eval'.
	ModeStandard Mode = "standard"
)

// ErrStandardDisabled is returned for ModeStandard by a Bundle built
// without Standard().
var ErrStandardDisabled = errors.New("alpine: the standard build is not enabled; build the bundle with alpine.Standard() (it needs 'unsafe-eval' in script-src)")

// ErrUnknownMode is returned for a mode other than "", csp, and standard.
var ErrUnknownMode = errors.New(`alpine: unknown mode; use "csp" or "standard"`)

var (
	//go:embed dist/alpine-csp.min.js
	cspBuild []byte
	//go:embed dist/alpine.min.js
	standardBuild []byte
	//go:embed fletch.js
	pluginSource []byte
)

// Option configures a Bundle.
type Option func(*Bundle)

// Standard serves the standard alpinejs build beside the CSP build and makes
// it the default, so x-data="{ open: false }" style inline expressions work.
// The page's CSP must then allow 'unsafe-eval' in script-src.
func Standard() Option { return func(b *Bundle) { b.mode = ModeStandard } }

type script struct {
	path string
	body []byte
}

func newScript(name string, banner string, src []byte) *script {
	body := append([]byte(banner), src...)
	sum := sha256.Sum256(body)
	return &script{path: Prefix + name + "." + hex.EncodeToString(sum[:4]) + ".js", body: body}
}

// Bundle is the set of scripts an app serves: the $fletch plugin, the CSP
// build, and, with Standard(), the standard build.
type Bundle struct {
	mode     Mode
	plugin   *script
	csp      *script
	standard *script
	byPath   map[string]*script
}

// New builds a Bundle. Scripts are content-hashed, so their URLs change
// whenever their bytes do and can be cached forever.
func New(opts ...Option) *Bundle {
	b := &Bundle{mode: ModeCSP}
	for _, o := range opts {
		o(b)
	}
	const license = " | (c) 2019-2025 Caleb Porzio and contributors | MIT License */\n"
	b.plugin = newScript("fletch", "", pluginSource)
	b.csp = newScript("alpine-csp", "/*! @alpinejs/csp v"+Version+license, cspBuild)
	b.byPath = map[string]*script{b.plugin.path: b.plugin, b.csp.path: b.csp}
	if b.mode == ModeStandard {
		b.standard = newScript("alpine", "/*! alpinejs v"+Version+license, standardBuild)
		b.byPath[b.standard.path] = b.standard
	}
	return b
}

// Mode is the build Tags uses when it is given no mode.
func (b *Bundle) Mode() Mode { return b.mode }

// Paths lists every URL path Handler serves: the plugin, the CSP build,
// and the standard build when it is enabled.
func (b *Bundle) Paths() []string {
	out := []string{b.plugin.path, b.csp.path}
	if b.standard != nil {
		out = append(out, b.standard.path)
	}
	return out
}

// Handler serves the scripts at Paths as immutable JavaScript and answers
// 404 for any other path.
func (b *Bundle) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s := b.byPath[r.URL.Path]
		if s == nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(s.body))
	})
}

// Tags returns the script tags that load the plugin and then the Alpine
// build of mode ("" for the bundle's Mode), both deferred, so the plugin is
// registered before Alpine starts. A non-empty nonce is written on both.
func (b *Bundle) Tags(mode Mode, nonce string) (string, error) {
	var build *script
	switch mode {
	case "":
		build = b.csp
		if b.mode == ModeStandard {
			build = b.standard
		}
	case ModeCSP:
		build = b.csp
	case ModeStandard:
		if b.standard == nil {
			return "", ErrStandardDisabled
		}
		build = b.standard
	default:
		return "", ErrUnknownMode
	}
	return scriptTag(b.plugin.path, nonce) + scriptTag(build.path, nonce), nil
}

func scriptTag(src, nonce string) string {
	tag := `<script defer src="` + html.EscapeString(src) + `"`
	if nonce != "" {
		tag += ` nonce="` + html.EscapeString(nonce) + `"`
	}
	return tag + `></script>`
}
