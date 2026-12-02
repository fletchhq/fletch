// Package assets is the runtime half of Fletch's asset pipeline: it maps
// logical asset names to fingerprinted URLs and serves the built files. It
// depends on nothing outside the standard library; the build half lives in
// the separate assets/pipeline module.
package assets

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
)

// ErrUnknownAsset is returned by Resolve for a logical name not in the manifest.
var ErrUnknownAsset = errors.New("assets: unknown asset")

// Asset is one built file as templates see it.
type Asset struct {
	// Logical is the source-relative name, such as "app.css".
	Logical string `json:"logical"`
	// URL is the fingerprinted public URL, with the CDN prefix when one is set.
	URL string `json:"url"`
	// Integrity is the Subresource Integrity value, such as "sha384-...".
	Integrity string `json:"integrity,omitempty"`
	// ContentType is the media type of the uncompressed file.
	ContentType string `json:"content_type,omitempty"`
}

// Manifest maps logical names to built assets. The pipeline writes it as
// manifest.json next to the built files.
type Manifest struct {
	Entries map[string]Asset `json:"entries"`
	// Built is the RFC 3339 time of the build.
	Built string `json:"built,omitempty"`
}

// ManifestFile is the name the pipeline gives the manifest in the build
// output.
const ManifestFile = "manifest.json"

// ReadManifest reads manifest.json from the root of fsys, such as the
// embedded build output.
func ReadManifest(fsys fs.FS) (Manifest, error) {
	b, err := fs.ReadFile(fsys, ManifestFile)
	if err != nil {
		return Manifest{}, fmt.Errorf("assets: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return Manifest{}, fmt.Errorf("assets: %s: %w", ManifestFile, err)
	}
	for logical, a := range m.Entries {
		if a.Logical == "" {
			a.Logical = logical
			m.Entries[logical] = a
		}
	}
	return m, nil
}

// Description is what a Resolver reports about itself for `fletch ax inspect`.
// Settings are already redacted.
type Description struct {
	Provider        string            `json:"provider"`
	Settings        map[string]string `json:"settings,omitempty"`
	Transformers    []string          `json:"transformers,omitempty"`
	CDN             string            `json:"cdn,omitempty"`
	Precompress     []string          `json:"precompress,omitempty"`
	SRI             string            `json:"sri,omitempty"`
	ManifestEntries int               `json:"manifest_entries"`
}

// Resolver turns logical asset names into URLs and serves the files behind
// them. Implementations must not do I/O in their constructors.
type Resolver interface {
	// Resolve returns the asset for a logical name, or ErrUnknownAsset.
	Resolve(ctx context.Context, logical string) (Asset, error)
	// Handler serves /assets/*: the fingerprinted file, or its .br or .gz
	// sibling chosen by Accept-Encoding.
	Handler() http.Handler
	// Describe reports the provider for AX inspection.
	Describe() Description
}
