# Crest plugins

An element plugin expands a custom tag, such as `<f:icon>`, at build time. Built-in elements use the same public API (`crest/ast`, `crest/plugin`) as third-party ones.

## Registering plugins

List plugins in `fletch.plugins.go` at the app root:

```go
//go:build fletchbuild

package main

import (
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/icon"
	"github.com/fletchhq/fletch/elements/img"
	"github.com/fletchhq/fletch/elements/markdown"
)

func main() {
	fletchbuild.Main(fletchbuild.Elements(icon.Element(), img.Element(), markdown.Element()))
}
```

`fletch gen` builds this into `.fletch/bin/compiler` with `CGO_ENABLED=0` and rebuilds it only when the file, `go.mod`, `go.sum`, a local package it imports, or the Go version changes. There is no `plugin.so`.

## Built-in elements

- `<f:icon name="lucide:check" size="16">` inlines `assets/icons/lucide/check.svg`. `name` must be a constant.
- `<f:img src="img/hero.jpg" preset="hero" alt="...">` renders a responsive picture through an image preset.
- `<f:markdown>` renders its raw body to HTML at build time.

## ElementSpec

Each plugin describes itself with a `plugin.ElementSpec`: tag, mode (`static_only`, `static_or_runtime`), whether it takes a raw body, and typed attributes (`string`, `int`, `bool`, `enum`, `url`, or a Go type name).

- W0330: the tag collides with a component in scope.
- W0331: unknown attribute, missing required attribute, or a value outside the type or enum.
- W0332: a dynamic value on a static-only attribute.
- W0340 to W0342: plugin build failures and bad results.

`fletch ax inspect elements --json` lists every registered element with its full spec, from `.fletch/bin/compiler describe --json`.

## Determinism

Plugins must give the same bytes for the same input. Artifacts go to `assets/gen/` and are committed. `fletch check --cold-plugins` builds twice with empty caches and reports W0343 when output differs or a committed artifact is stale.
