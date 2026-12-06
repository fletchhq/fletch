// Package fletchbuild is the main function of an app's Crest compiler. An
// app lists its element plugins in fletch.plugins.go at its root:
//
//	//go:build fletchbuild
//
//	package main
//
//	import (
//		"fletch.page/cmd/fletchbuild"
//		"fletch.page/elements/icon"
//	)
//
//	func main() { fletchbuild.Main(fletchbuild.Elements(icon.Element())) }
//
// and the fletch CLI builds it, with CGO_ENABLED=0, into .fletch/bin/compiler.
package fletchbuild

import (
	"fletch.page/crest/plugin"
	"fletch.page/crest/tools/compilerhost"
)

// Option configures the compiler.
type Option = compilerhost.Option

// Elements registers element plugins with the compiler.
func Elements(ps ...plugin.ElementPlugin) Option { return compilerhost.Elements(ps...) }

// Main runs the compiler on os.Args and exits.
func Main(opts ...Option) { compilerhost.Main(opts...) }
