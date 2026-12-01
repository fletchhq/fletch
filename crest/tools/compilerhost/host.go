// Package compilerhost is the plugin build host: the main function of a
// compiler binary built from a build-tagged plugin list (crest.plugins.go
// with tag crestbuild, or fletch.plugins.go with tag fletchbuild).
//
//	//go:build crestbuild
//
//	package main
//
//	func main() { compilerhost.Main(compilerhost.Elements(shots.CodeShot())) }
package compilerhost

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
)

type host struct {
	plugins []plugin.ElementPlugin
}

// Option configures the host.
type Option func(*host)

// Elements registers element plugins with the compiler.
func Elements(ps ...plugin.ElementPlugin) Option {
	return func(h *host) { h.plugins = append(h.plugins, ps...) }
}

// Main runs the host on os.Args and exits.
func Main(opts ...Option) {
	os.Exit(Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr, opts...))
}

const usage = `usage:
  compiler describe --json            list registered element specs
  compiler compile [flags] [dirs]     generate _crest.go files (alias: gen)
  compiler check [flags] [dirs]       report diagnostics without writing

check flags:
  --json           print diagnostics as JSON
  --go=false       skip type-checking the generated code with go build
  --cold-plugins   rebuild plugin output twice with empty caches and report
                   W0343 when it differs between runs or from the committed
                   artifacts in --assets

dirs default to "."; "dir/..." includes every directory below dir.`

// Run executes one subcommand and returns the exit code.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, opts ...Option) int {
	h := &host{}
	for _, o := range opts {
		o(h)
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fl := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fl.SetOutput(stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	assets := fl.String("assets", filepath.Join(".crest", "assets"), "directory for plugin artifacts")
	prefix := fl.String("asset-prefix", "/assets", "URL prefix the artifacts are served under")
	cache := fl.String("cache", filepath.Join(".crest", "cache"), "plugin build cache directory")
	typecheck := fl.Bool("go", true, "check: type-check the generated code with go build")
	cold := fl.Bool("cold-plugins", false, "check: verify plugins are deterministic against an empty cache")
	if err := fl.Parse(args[1:]); err != nil {
		return 2
	}
	sinkDir := *assets
	if args[0] == "check" {
		scratch, err := os.MkdirTemp("", "crest-check-assets-")
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		defer os.RemoveAll(scratch)
		sinkDir = scratch
	}
	c := compiler.New(
		compiler.WithPlugins(h.plugins...),
		compiler.WithSink(plugin.DirSink(sinkDir, *prefix)),
		compiler.WithCache(plugin.FileCache(*cache)),
	)
	switch args[0] {
	case "describe":
		specs := c.Specs()
		if specs == nil {
			specs = []plugin.ElementSpec{}
		}
		return writeJSON(stdout, specs)
	case "compile", "gen", "check":
		dirs, err := expandDirs(fl.Args())
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		var diags []plugin.Diagnostic
		if args[0] == "check" {
			if diags, err = check(ctx, c, dirs, *typecheck); err == nil && *cold {
				var cd []plugin.Diagnostic
				cd, err = coldPlugins(ctx, h.plugins, dirs, *assets, *prefix)
				diags = append(diags, cd...)
			}
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
		} else if diags, err = c.Generate(ctx, dirs...); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		if *asJSON {
			if diags == nil {
				diags = []plugin.Diagnostic{}
			}
			writeJSON(stdout, diags)
		} else {
			for _, d := range diags {
				fmt.Fprintf(stderr, "%s:%d:%d: %s %s: %s\n", d.File, d.Line, d.Col, d.Severity, d.Code, d.Message)
			}
		}
		if compiler.HasErrors(diags) {
			return 1
		}
		return 0
	}
	fmt.Fprintln(stderr, usage)
	return 2
}

func check(ctx context.Context, c *compiler.Compiler, dirs []string, typecheck bool) ([]plugin.Diagnostic, error) {
	if typecheck {
		return c.Check(ctx, dirs...)
	}
	var diags []plugin.Diagnostic
	for _, d := range dirs {
		outs, err := c.CompileDir(ctx, d)
		if err != nil {
			return diags, err
		}
		for _, o := range outs {
			diags = append(diags, o.Diagnostics...)
		}
	}
	return diags, nil
}

func writeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return 1
	}
	return 0
}

func expandDirs(args []string) ([]string, error) {
	if len(args) == 0 {
		args = []string{"."}
	}
	var dirs []string
	for _, a := range args {
		root, rec := strings.CutSuffix(filepath.ToSlash(a), "/...")
		if !rec {
			dirs = append(dirs, a)
			continue
		}
		if root == "" {
			root = "."
		}
		err := filepath.WalkDir(filepath.FromSlash(root), func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return err
			}
			name := d.Name()
			if p != filepath.FromSlash(root) && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			dirs = append(dirs, p)
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return dirs, nil
}
