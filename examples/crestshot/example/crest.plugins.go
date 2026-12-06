//go:build crestbuild

package main

import (
	"fletch.page/crest/tools/compilerhost"
	"fletch.page/examples/crestshot"
)

func main() { compilerhost.Main(compilerhost.Elements(crestshot.Element())) }
