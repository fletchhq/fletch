// Package pipeline is the build half of Fletch's asset pipeline: the
// interfaces the CLI drives to turn source assets into fingerprinted,
// compressed output and a manifest. It is a toolchain module and is never
// linked into an application binary.
package pipeline

import (
	"context"
	"io/fs"
	"net/http"

	"github.com/fletchhq/fletch/assets"
)

// Mode selects between development and production behavior.
type Mode int

const (
	// Dev serves from disk, skips minification and fingerprinting, and
	// rebuilds only what changed.
	Dev Mode = iota
	// Prod fingerprints, minifies, compresses, and writes the manifest.
	Prod
)

// String returns "dev" or "prod".
func (m Mode) String() string {
	switch m {
	case Dev:
		return "dev"
	case Prod:
		return "prod"
	}
	return "unknown"
}

// File is one output file of a transform.
type File struct {
	// Path is the output path relative to the build root.
	Path string
	// Data is the file content.
	Data []byte
	// ContentType is the media type, when known.
	ContentType string
}

// Input is what a Transformer receives for one logical asset.
type Input struct {
	// Logical is the source-relative name, such as "app.css".
	Logical string
	// Src holds the asset sources.
	Src fs.FS
	// Mode is Dev or Prod.
	Mode Mode
}

// Output is what a Transformer produces.
type Output struct {
	// Files are the outputs. One input may produce several, such as a bundle
	// and its source map.
	Files []File
	// Deps lists the files read, so dev rebuilds only what changed.
	Deps []string
}

// Transformer converts one kind of source asset into output files.
type Transformer interface {
	// Name identifies the transformer in AX output, such as "tailwind",
	// "esbuild", or "copy".
	Name() string
	// Match reports whether the transformer handles a logical path, by
	// extension or path prefix. The first match wins, app transformers first.
	Match(logical string) bool
	// Transform builds one logical asset.
	Transform(ctx context.Context, in Input) (Output, error)
}

// DevEventKind says what a dev client must do after a change.
type DevEventKind string

const (
	// DevCSS asks the client to swap stylesheets without a page reload.
	DevCSS DevEventKind = "css"
	// DevReload asks the client to reload the page.
	DevReload DevEventKind = "reload"
	// DevFull asks for a full rebuild, then a reload.
	DevFull DevEventKind = "full"
)

// DevEvent is sent to dev clients when a rebuild finishes.
type DevEvent struct {
	Kind DevEventKind
	// Paths are the logical names affected.
	Paths []string
}

// Pipeline builds and serves assets.
type Pipeline interface {
	// Changed rebuilds the outputs affected by the changed source paths in
	// dev and reports what clients should do.
	Changed(ctx context.Context, paths []string) ([]DevEvent, error)
	// Build runs a production build into dst: fingerprint, rewrite
	// references, compress, and write manifest.json.
	Build(ctx context.Context, dst string) (*assets.Manifest, error)
	// Emit stores a content-addressed artifact from a Crest plugin and
	// returns its Asset.
	Emit(ctx context.Context, kind, ext string, data []byte) (assets.Asset, error)
	// DevHandler serves assets from disk in dev, or proxies to an external
	// dev server.
	DevHandler() http.Handler
}
