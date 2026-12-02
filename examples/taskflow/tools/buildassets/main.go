// Command buildassets runs the Fletch asset pipeline over ../../assets
// and writes the fingerprinted build and manifest.json to ../../public/dist,
// which the app embeds. It copies the stylesheet as it is: the default
// pipeline would download Tailwind for any .css file, and TaskFlow's
// stylesheet needs no Tailwind. Run it from examples/taskflow:
//
//	cd tools/buildassets && go run . ../../assets ../../public/dist
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/assets/pipeline"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: buildassets <assets dir> <output dir>")
		os.Exit(2)
	}
	src, dst := os.Args[1], os.Args[2]
	if err := os.RemoveAll(dst); err != nil {
		fatal(err)
	}
	p := pipeline.New(src, pipeline.WithTransformers(pipeline.Copy()))
	m, err := p.Build(context.Background(), dst)
	if err != nil {
		fatal(err)
	}
	m.Built = ""
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, assets.ManifestFile), b, 0o644); err != nil {
		fatal(err)
	}
	fmt.Printf("%d assets built into %s\n", len(m.Entries), dst)
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
