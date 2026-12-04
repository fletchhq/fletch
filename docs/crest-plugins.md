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

- `<f:icon name="lucide:check" size="16">` inlines `assets/icons/lucide/check.svg`. See [`<f:icon>`](#ficon).
- `<f:img src="img/hero.jpg" preset="hero" alt="...">` renders a responsive picture through an image preset.
- `<f:markdown>` renders its raw body to HTML at build time.

## `<f:icon>`

| Attribute | Type | |
| --- | --- | --- |
| `name` | string | `"set:icon"` reads `assets/icons/set/icon.svg`; `"icon"` reads `assets/icons/icon.svg` |
| `size` | int | width and height in pixels, default 20 |
| `class` | string | replaces the SVG's class |
| `stroke` | float64 | `stroke-width`, such as `1.75`; replaces the SVG's own. Unset keeps it |

Every attribute takes a literal or a Go expression:

```html
<f:icon name="lucide:check" stroke="1.75" />
<f:icon name="lucide:chevron-down" size={s.ChevronSize()} class={cls} />
<f:icon name={n.Icon} size={16} stroke={2} />
```

- All constant (a literal, or a constant expression such as `{2}`): the SVG is inlined at build time, and an unknown name fails the build (W0340).
- `name` constant, another attribute a Go expression: the name is still checked at build time; the SVG read then is rendered through `iconset.Source` with the runtime values.
- `name` a Go expression: the icon is looked up when the page renders, in the set the app installs once at startup with `github.com/fletchhq/fletch/elements/icon/iconset`:

```go
//go:embed assets/icons
var icons embed.FS

sub, _ := fs.Sub(icons, "assets/icons")
iconset.Use(iconset.New(sub))
```

A Go expression for `size` or `stroke` may have any integer, float, or string type; the generated code passes it through `iconset.Size` or `iconset.Stroke`. A string must hold a plain decimal number (`"16"`, `"1.75"`); `""` means unset. A value that is not a whole positive size, or not a positive finite stroke, fails the render with an error and writes nothing, and only the parsed number is ever written into the markup. A constant string that is not a number, such as `size={"16px"}`, fails the build.

An unknown or malformed dynamic name, or rendering before `iconset.Use`, fails the render with `iconset.ErrUnknownIcon` or `iconset.ErrNoSet`. `class` is attribute-escaped and a name must match `set:icon` (lowercase letters, digits, dashes), so template data cannot inject markup.

The rendered `<svg>` carries `focusable="false"`, and `aria-hidden="true"` unless the SVG labels itself with `aria-label`, `aria-labelledby`, or a `<title>`.

## ElementSpec

Each plugin describes itself with a `plugin.ElementSpec`: tag, mode (`static_only`, `static_or_runtime`), whether it takes a raw body, and typed attributes (`string`, `int`, `bool`, `enum`, `url`, or a Go type name).

- W0330: the tag collides with a component in scope.
- W0331: unknown attribute, missing required attribute, or a value outside the type or enum.
- W0332: a dynamic value on a static-only attribute.
- W0340 to W0342: plugin build failures and bad results.

`fletch ax inspect elements --json` lists every registered element with its full spec, from `.fletch/bin/compiler describe --json`.

## Determinism

Plugins must give the same bytes for the same input. Artifacts go to `assets/gen/` and are committed. `fletch check --cold-plugins` builds twice with empty caches and reports W0343 when output differs or a committed artifact is stale.
