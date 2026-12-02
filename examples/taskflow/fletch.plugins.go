//go:build fletchbuild

package main

import (
	"github.com/fletchhq/fletch/cmd/fletchbuild"
	"github.com/fletchhq/fletch/elements/icon"
	"github.com/fletchhq/fletch/elements/img"
	"github.com/fletchhq/fletch/examples/taskflow/app/presets"
)

func main() {
	fletchbuild.Main(fletchbuild.Elements(
		icon.Element(),
		img.Element(img.Presets(presets.All...)),
	))
}
