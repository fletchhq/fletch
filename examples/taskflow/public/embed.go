// Package public embeds the built assets: fingerprinted files, their .br
// and .gz siblings, and manifest.json, as written by tools/buildassets.
package public

import (
	"embed"
	"io/fs"
)

//go:embed dist
var files embed.FS

// Dist returns the build output, with manifest.json at its root.
func Dist() fs.FS {
	sub, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}
