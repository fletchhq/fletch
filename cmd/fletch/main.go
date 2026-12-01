// Command fletch is the Fletch CLI.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/crest/tools/compilerhost"
	"github.com/fletchhq/fletch/elements/icon"
)

const usage = `usage:
  fletch ax inspect [--json]          subsystems, assets, images, and Crest elements
  fletch inspect routes [--json]      registered routes
  fletch inspect components [--json]  registered components
  fletch gen [dir...]                 compile .crest files; uses fletch.plugins.go when present`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// newApp is the app the CLI inspects: the defaults plus the built-in elements.
func newApp() *fletch.App {
	return fletch.New(fletch.WithElements(icon.Element()))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 && args[0] == "gen" {
		return gen(context.Background(), args[1:], stdout, stderr)
	}
	if len(args) < 2 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fl := flag.NewFlagSet(args[0]+" "+args[1], flag.ContinueOnError)
	fl.SetOutput(stderr)
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(args[2:]); err != nil {
		return 2
	}
	if fl.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	reg := newApp().Registry()
	switch args[0] + " " + args[1] {
	case "ax inspect":
		if *asJSON {
			return write(stdout, stderr, reg.InspectJSON)
		}
		printInspect(stdout, reg.Report())
		return 0
	case "inspect routes":
		if *asJSON {
			return write(stdout, stderr, reg.RoutesJSON)
		}
		for _, r := range reg.Routes() {
			fmt.Fprintf(stdout, "%-6s %s\n", r.Method, r.Pattern)
		}
		return 0
	case "inspect components":
		comps := reg.Components()
		if *asJSON {
			if comps == nil {
				comps = []ax.ComponentInfo{}
			}
			return write(stdout, stderr, func() ([]byte, error) {
				b, err := json.MarshalIndent(comps, "", "  ")
				return append(b, '\n'), err
			})
		}
		for _, c := range comps {
			fmt.Fprintf(stdout, "%-24s %s\n", c.Name, c.Package)
		}
		return 0
	}
	fmt.Fprintln(stderr, usage)
	return 2
}

func write(stdout, stderr io.Writer, render func() ([]byte, error)) int {
	b, err := render()
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	stdout.Write(b)
	return 0
}

func printInspect(w io.Writer, rep ax.InspectReport) {
	fmt.Fprintf(w, "fletch %s\n\nsubsystems:\n", rep.Fletch)
	names := make([]string, 0, len(rep.Subsystems))
	for name := range rep.Subsystems {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		fmt.Fprintf(w, "  %-9s %s\n", name, rep.Subsystems[name].Provider)
	}
	if rep.Assets != nil {
		fmt.Fprintf(w, "\nassets: %d manifest entries\n", rep.Assets.Manifest.Entries)
	}
	if rep.Images != nil {
		presets := make([]string, 0, len(rep.Images.Presets))
		for _, p := range rep.Images.Presets {
			presets = append(presets, p.Name)
		}
		fmt.Fprintf(w, "images: formats %s; presets %s\n", strings.Join(rep.Images.Formats, ", "), orNone(presets))
	}
	fmt.Fprintln(w, "\nelements:")
	for _, e := range rep.Elements {
		fmt.Fprintf(w, "  <%s> %s (%s)\n", e.Tag, e.Mode, e.Source)
	}
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

const pluginsFile = "fletch.plugins.go"

// gen compiles templates. With a fletch.plugins.go in the working directory
// it runs the app's own compiler, built into .fletch/bin and rebuilt only
// when its inputs change; without one it uses the built-in elements.
func gen(ctx context.Context, dirs []string, stdout, stderr io.Writer) int {
	args := append([]string{"compile"}, dirs...)
	if _, err := os.Stat(pluginsFile); errors.Is(err, fs.ErrNotExist) {
		return compilerhost.Run(ctx, args, stdout, stderr, compilerhost.Elements(icon.Element()))
	}
	bin, err := ensureCompiler(ctx, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode()
		}
		fmt.Fprintln(stderr, "fletch gen:", err)
		return 1
	}
	return 0
}

// ensureCompiler returns the path of .fletch/bin/compiler, building it when
// it is missing or its cache key (plugins file, the in-module packages it
// imports, go.mod, go.sum, Go version) has changed.
func ensureCompiler(ctx context.Context, stderr io.Writer) (string, error) {
	bin := filepath.Join(".fletch", "bin", "compiler")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	key, err := compilerKey(ctx)
	if err != nil {
		return "", err
	}
	keyFile := bin + ".key"
	if old, err := os.ReadFile(keyFile); err == nil && string(old) == key {
		if _, err := os.Stat(bin); err == nil {
			return bin, nil
		}
	}
	fmt.Fprintln(stderr, "fletch: building", bin)
	cmd := exec.CommandContext(ctx, "go", "build", "-tags", "fletchbuild", "-o", bin, "./"+pluginsFile)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	cmd.Stdout, cmd.Stderr = stderr, stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("building %s: %w", bin, err)
	}
	return bin, os.WriteFile(keyFile, []byte(key), 0o644)
}

func compilerKey(ctx context.Context) (string, error) {
	ver, err := exec.CommandContext(ctx, "go", "env", "GOVERSION").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOVERSION: %w", err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", strings.TrimSpace(string(ver)))
	for _, name := range []string{pluginsFile, "go.mod", "go.sum"} {
		b, err := os.ReadFile(name)
		if err != nil && !(name == "go.sum" && errors.Is(err, fs.ErrNotExist)) {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:%s\x00", name, len(b), b)
	}
	files, err := localSources()
	if err != nil {
		return "", err
	}
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:%s\x00", filepath.ToSlash(name), len(b), b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// localSources lists, sorted, the .go files of every package in this module
// that fletch.plugins.go imports directly or transitively.
func localSources() ([]string, error) {
	mod, err := modulePath()
	if err != nil {
		return nil, err
	}
	bctx := build.Default
	bctx.CgoEnabled = false
	bctx.BuildTags = []string{"fletchbuild"}
	seen := map[string]bool{}
	var files []string
	queue := []string{pluginsFile}
	for len(queue) > 0 {
		f := queue[0]
		queue = queue[1:]
		parsed, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
		if err != nil {
			return nil, err
		}
		for _, imp := range parsed.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				return nil, err
			}
			rel, ok := strings.CutPrefix(path, mod)
			if !ok || (rel != "" && rel[0] != '/') {
				continue
			}
			dir := filepath.FromSlash(strings.TrimPrefix(rel, "/"))
			if dir == "" {
				dir = "."
			}
			if seen[dir] {
				continue
			}
			seen[dir] = true
			entries, err := os.ReadDir(dir)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
					continue
				}
				match, err := bctx.MatchFile(dir, e.Name())
				if err != nil {
					return nil, err
				}
				if !match {
					continue
				}
				name := filepath.Join(dir, e.Name())
				files = append(files, name)
				queue = append(queue, name)
			}
		}
	}
	slices.Sort(files)
	return files, nil
}

func modulePath() (string, error) {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			mod := strings.TrimSpace(rest)
			if i := strings.Index(mod, "//"); i >= 0 {
				mod = strings.TrimSpace(mod[:i])
			}
			if u, err := strconv.Unquote(mod); err == nil {
				mod = u
			}
			return mod, nil
		}
	}
	return "", errors.New("go.mod has no module directive")
}
