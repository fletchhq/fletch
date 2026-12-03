package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/assets/pipeline"
)

const assetsUsage = "usage: fletch assets build [--src resources] [--out public/dist] [--json]"

func assetsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "build" {
		fmt.Fprintln(stderr, assetsUsage)
		return 2
	}
	fl := newFlags("assets build", stderr)
	src := fl.String("src", "", "source directory (default resources/, else assets/)")
	out := fl.String("out", filepath.Join("public", "dist"), "output directory")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args[1:], "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, assetsUsage)
		return 2
	}
	if *src == "" {
		if *src = assetSourceRoot(); *src == "" {
			fmt.Fprintln(stderr, "fletch assets build: no resources/ or assets/ directory here")
			return 1
		}
	}
	m, err := buildAssets(ctx, *src, *out)
	if err != nil {
		fmt.Fprintln(stderr, "fletch assets build:", err)
		return 1
	}
	if *asJSON {
		return writeValue(stdout, stderr, m)
	}
	names := make([]string, 0, len(m.Entries))
	for n := range m.Entries {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(stdout, "%-24s %s\n", n, m.Entries[n].URL)
	}
	fmt.Fprintf(stdout, "built %d assets from %s into %s\n", len(m.Entries), filepath.ToSlash(*src), filepath.ToSlash(*out))
	return 0
}

// buildAssets runs the default pipeline over src into out. A previous build
// in out, recognized by its manifest, is replaced so old fingerprints do not
// pile up.
func buildAssets(ctx context.Context, src, out string) (*assets.Manifest, error) {
	if _, err := os.Stat(filepath.Join(out, assets.ManifestFile)); err == nil {
		if err := os.RemoveAll(out); err != nil {
			return nil, err
		}
	}
	return pipeline.New(src).Build(ctx, out)
}
