// Package docs holds Fletch's framework docs. They ship with the module, so
// the copy in the module cache always matches the version an app pins, and
// the fletch CLI embeds the same files for `fletch docs search`.
package docs

import "embed"

// FS holds every Markdown doc at the root of this directory.
//
//go:embed *.md
var FS embed.FS
