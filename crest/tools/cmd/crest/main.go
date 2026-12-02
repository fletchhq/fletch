// Command crest generates Go from .crest templates.
//
//	crest gen [dirs]           write _crest.go files
//	crest check --json [dirs]  print diagnostics
//	crest describe --json      list plugin element specs
//	crest lsp [flags]          language server on stdio (wraps gopls)
//
// When the current directory has a crest.plugins.go (build tag crestbuild),
// crest builds it into .crest/bin/compiler, rebuilding only when its inputs
// change, and runs that binary instead of the built-in compiler.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/tools/compilerhost"
	"github.com/fletchhq/fletch/crest/tools/lsp"
)

const pluginsFile = "crest.plugins.go"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "lsp" {
		os.Exit(lspCmd(os.Args[2:]))
	}
	bin, err := pluginCompiler(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "crest:", err)
		os.Exit(1)
	}
	if bin == "" {
		os.Exit(compilerhost.Run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
	}
	cmd := exec.Command(bin, os.Args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			os.Exit(exit.ExitCode())
		}
		fmt.Fprintln(os.Stderr, "crest:", err)
		os.Exit(1)
	}
}

// lspCmd serves the language server. With a crest.plugins.go it reads
// element specs from the plugin compiler, building it first if needed.
func lspCmd(args []string) int {
	var opts []lsp.Option
	bin, err := pluginCompiler(".")
	if err != nil {
		fmt.Fprintln(os.Stderr, "crest lsp:", err)
	} else if bin != "" {
		opts = append(opts, lsp.WithCompilerBinary(bin))
	}
	return lsp.Run(context.Background(), args, os.Stdin, os.Stdout, os.Stderr, opts...)
}

// pluginCompiler returns the path of the plugin compiler for dir, building
// it when its key changed, or "" when dir has no crest.plugins.go.
func pluginCompiler(dir string) (string, error) {
	if _, err := os.Stat(filepath.Join(dir, pluginsFile)); errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	key, err := compilerKey(dir)
	if err != nil {
		return "", err
	}
	name := "compiler"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(dir, ".crest", "bin", name)
	keyFile := bin + ".key"
	if old, err := os.ReadFile(keyFile); err == nil && string(old) == key {
		if _, err := os.Stat(bin); err == nil {
			return bin, nil
		}
	}
	cmd := exec.Command("go", "build", "-tags", "crestbuild", "-o", bin, "./"+pluginsFile)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("building %s: %v\n%s", pluginsFile, err, out)
	}
	return bin, os.WriteFile(keyFile, []byte(key), 0o644)
}

// compilerKey hashes everything the compiler binary depends on: the plugin
// list, go.mod, go.sum, the Go version, this CLI's build, and the sources of
// in-module packages the plugin list imports.
func compilerKey(dir string) (string, error) {
	h := sha256.New()
	add := func(name string, b []byte) {
		fmt.Fprintf(h, "%s:%d:", name, len(b))
		h.Write(b)
	}
	for _, f := range []string{pluginsFile, "go.mod", "go.sum"} {
		b, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		add(f, b)
	}
	add("go", []byte(runtime.Version()))
	if exe, err := os.Executable(); err == nil {
		if st, err := os.Stat(exe); err == nil {
			add("cli", []byte(strconv.FormatInt(st.ModTime().UnixNano(), 10)))
		}
	}
	mod, err := modulePath(dir)
	if err != nil {
		return "", err
	}
	f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, pluginsFile), nil, parser.ImportsOnly)
	if err != nil {
		return "", err
	}
	var local []string
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		if rel, ok := strings.CutPrefix(p, mod+"/"); ok {
			local = append(local, rel)
		}
	}
	sort.Strings(local)
	for _, rel := range local {
		files, _ := filepath.Glob(filepath.Join(dir, filepath.FromSlash(rel), "*.go"))
		sort.Strings(files)
		for _, file := range files {
			b, err := os.ReadFile(file)
			if err != nil {
				return "", err
			}
			add(file, b)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func modulePath(dir string) (string, error) {
	b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return "", err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`), nil
		}
	}
	return "", errors.New("go.mod has no module line")
}
