//go:build crestbuild

package main

import (
	"github.com/fletchhq/fletch/crest/tools/compilerhost"
	"github.com/fletchhq/fletch/examples/crestshot"
)

func main() { compilerhost.Main(compilerhost.Elements(crestshot.Element())) }
