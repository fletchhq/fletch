//go:build fletchbuild

package main

import (
	"fletch.page/cmd/fletchbuild"
	"fletch.page/elements/icon"
	"fletch.page/elements/img"
	"fletch.page/examples/taskflow/app/presets"
)

func main() {
	fletchbuild.Main(fletchbuild.Elements(
		icon.Element(),
		img.Element(img.Presets(presets.All...)),
	))
}
