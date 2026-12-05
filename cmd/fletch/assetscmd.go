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
	"github.com/fletchhq/fletch/ax"
)

const assetsUsage = "usage: fletch assets build [--src resources] [--out public/dist] [--json]"

// viteConfigGlobs find a Vite project in the app root or one directory
// below it, such as web/vite.config.ts.
var viteConfigGlobs = []string{"vite.config.*", "*/vite.config.*"}

func assetsCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "build" {
		fmt.Fprintln(stderr, assetsUsage)
		return 2
	}
	fl := newFlags("assets build", stderr)
	src := fl.String("src", "", "source directory for the default pipeline (default: the Vite project of an app whose assets are assets.Vite, else resources/, else assets/)")
	out := fl.String("out", filepath.Join("public", "dist"), "output directory")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args[1:], "json")); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, assetsUsage)
		return 2
	}
	var m *assets.Manifest
	var err error
	label := ""
	if *src == "" {
		vite, verr := appVitePipeline(ctx, stderr)
		if verr != nil {
			fmt.Fprintln(stderr, "fletch assets build:", verr)
			return 1
		}
		if vite != nil {
			label = filepath.ToSlash(vite.Root()) + " (vite)"
			m, err = buildWith(ctx, vite, *out)
		} else if *src = assetSourceRoot(); *src == "" {
			fmt.Fprintln(stderr, "fletch assets build: no resources/ or assets/ directory here")
			return 1
		}
	}
	if label == "" {
		label = filepath.ToSlash(*src)
		m, err = buildAssets(ctx, *src, *out)
	}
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
	fmt.Fprintf(stdout, "built %d assets from %s into %s\n", len(m.Entries), label, filepath.ToSlash(*out))
	return 0
}

// buildAssets runs the default pipeline over src into out.
func buildAssets(ctx context.Context, src, out string) (*assets.Manifest, error) {
	return buildWith(ctx, pipeline.New(src), out)
}

// buildWith runs p into out. A previous build in out, recognized by its
// manifest, is replaced so old fingerprints do not pile up, but only once
// p has built into a staging directory beside it: a failed build leaves
// the last good build in place.
func buildWith(ctx context.Context, p pipeline.Pipeline, out string) (*assets.Manifest, error) {
	if _, err := os.Stat(filepath.Join(out, assets.ManifestFile)); err != nil {
		return p.Build(ctx, out)
	}
	parent, base := filepath.Split(filepath.Clean(out))
	if parent == "" {
		parent = "."
	}
	stage, err := os.MkdirTemp(parent, "."+base+".build-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stage)
	if err := os.Chmod(stage, 0o755); err != nil {
		return nil, err
	}
	m, err := p.Build(ctx, stage)
	if err != nil {
		return nil, err
	}
	old := stage + ".old"
	if err := os.Rename(out, old); err != nil {
		return nil, err
	}
	if err := os.Rename(stage, out); err != nil {
		_ = os.Rename(old, out)
		return nil, err
	}
	os.RemoveAll(old)
	return m, nil
}

// appVitePipeline returns the Vite build half, with the root and runtime
// the app reports, when the app's assets are assets.Vite, and nil
// otherwise. The app is built and inspected only when a vite.config.* file
// is in the app root or one directory below it, so an app without Vite is
// never compiled for this.
func appVitePipeline(ctx context.Context, stderr io.Writer) (*pipeline.VitePipeline, error) {
	found := false
	for _, g := range viteConfigGlobs {
		if m, _ := filepath.Glob(g); len(m) > 0 {
			found = true
		}
	}
	if !found {
		return nil, nil
	}
	src, pkg, err := detectApp()
	if err != nil || !src.answersInspect() {
		return nil, err
	}
	bin, err := ensureAppBinary(ctx, stderr, pkg)
	if err != nil {
		return nil, fmt.Errorf("reading the app's asset provider: %w", err)
	}
	var subs map[string]ax.SubsystemInfo
	if err := runInspect(ctx, bin, "subsystems", &subs); err != nil {
		return nil, fmt.Errorf("reading the app's asset provider: %w", err)
	}
	vite, _ := selectAssetPipelineAt(subs["assets"], "").(*pipeline.VitePipeline)
	return vite, nil
}
