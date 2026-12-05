package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ax"
)

const buildUsage = "usage: fletch build [-o <file>] [--os <goos>] [--arch <goarch>] [--ldflags <flags>] [--tags <tags>] [--skip-assets] [--json]"

// buildResult is what fletch build --json prints.
type buildResult struct {
	Binary     string  `json:"binary"`
	SizeBytes  int64   `json:"size_bytes"`
	DurationMS float64 `json:"duration_ms"`
	OS         string  `json:"os"`
	Arch       string  `json:"arch"`
	CGO        bool    `json:"cgo"`
	Codegen    bool    `json:"codegen"`
	Assets     bool    `json:"assets"`
	Tags       string  `json:"tags,omitempty"`
	LDFlags    string  `json:"ldflags,omitempty"`
}

// buildCmd generates templates and models, builds the assets, and compiles
// the app with CGO_ENABLED=0 into one binary.
func buildCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("build", stderr)
	var out string
	fl.StringVar(&out, "o", "", "output binary (default bin/<app name>)")
	fl.StringVar(&out, "out", "", "output binary (default bin/<app name>)")
	goos := fl.String("os", "", "target GOOS (default the host's)")
	goarch := fl.String("arch", "", "target GOARCH (default the host's)")
	ldflags := fl.String("ldflags", "", "flags for the Go linker")
	tags := fl.String("tags", "", "comma-separated Go build tags")
	skipAssets := fl.Bool("skip-assets", false, "do not build resources/, or the app's Vite project, into public/dist")
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json", "skip-assets")); err != nil || fl.NArg() > 0 {
		if *asJSON {
			writeJSONError(stdout, "bad_arguments", &ax.ToolError{Code: "bad_arguments", Message: buildUsage})
		} else {
			fmt.Fprintln(stderr, buildUsage)
		}
		return 2
	}
	// fail reports a failure: as {"error":{...}} on stdout with --json,
	// else as text on stderr.
	fail := func(code, msg, hint string) int {
		if *asJSON {
			writeJSONError(stdout, code, &ax.ToolError{Code: code, Message: msg, Hint: hint})
		} else {
			fmt.Fprintln(stderr, "fletch build: "+msg)
		}
		return 1
	}
	src, pkg, err := detectApp()
	if err != nil {
		if *asJSON {
			writeJSONError(stdout, "build_failed", err)
			return 1
		}
		fmt.Fprintln(stderr, "fletch build:", err)
		return 1
	}
	if src == noApp || pkg == "" {
		return fail("no_app", "run it in the app root, next to a go.mod that requires github.com/fletchhq/fletch, with a main package in the root or under ./cmd", "create an app with fletch new <name>")
	}
	start := time.Now()
	progress := stdout
	errOut := stderr
	var genErr bytes.Buffer
	if *asJSON {
		progress, errOut = stderr, io.MultiWriter(stderr, &genErr)
	}
	res := buildResult{OS: orDefault(*goos, runtime.GOOS), Arch: orDefault(*goarch, runtime.GOARCH), Tags: *tags, LDFlags: *ldflags}

	if hasCodegenInputs() {
		if code := gen(ctx, nil, progress, errOut); code != 0 {
			if *asJSON {
				writeJSONError(stdout, "codegen_failed", &ax.ToolError{Code: "codegen_failed", Message: strings.TrimSpace(genErr.String()), Hint: "fix the errors, then run fletch gen"})
			}
			return code
		}
		res.Codegen = true
	}
	if !*skipAssets {
		dist := filepath.Join("public", "dist")
		vite, err := appVitePipeline(ctx, errOut)
		if err != nil {
			return fail("assets_failed", "assets: "+err.Error(), "fix the app so it builds, or pass --skip-assets")
		}
		if vite != nil {
			if _, err := buildWith(ctx, vite, dist); err != nil {
				return fail("assets_failed", "assets: "+err.Error(), "fix the Vite project, install its packages, or pass --skip-assets")
			}
			res.Assets = true
		} else if root := assetSourceRoot(); root != "" {
			if _, err := buildAssets(ctx, root, dist); err != nil {
				return fail("assets_failed", "assets: "+err.Error(), "fix the asset sources, or pass --skip-assets")
			}
			res.Assets = true
		}
	}

	if out == "" {
		out = filepath.Join("bin", appBinaryName(pkg))
	}
	if res.OS == "windows" && !strings.HasSuffix(out, ".exe") {
		out += ".exe"
	}
	abs, err := filepath.Abs(out)
	if err != nil {
		return fail("build_failed", err.Error(), "")
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return fail("build_failed", err.Error(), "")
	}
	goArgs := []string{"build", "-trimpath", "-o", abs}
	if *tags != "" {
		goArgs = append(goArgs, "-tags", *tags)
	}
	if *ldflags != "" {
		goArgs = append(goArgs, "-ldflags", *ldflags)
	}
	goArgs = append(goArgs, pkg)
	cmd := exec.CommandContext(ctx, "go", goArgs...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+res.OS, "GOARCH="+res.Arch)
	if b, err := cmd.CombinedOutput(); err != nil {
		if *asJSON {
			return fail("go_build_failed", fmt.Sprintf("go build failed: %v\n%s", err, bytes.TrimSpace(b)), "fix the Go errors above, then run fletch build again")
		}
		fmt.Fprintf(stderr, "fletch build: go build failed: %v\n%s", err, b)
		return 1
	}
	st, err := os.Stat(abs)
	if err != nil {
		return fail("build_failed", err.Error(), "")
	}
	res.Binary, res.SizeBytes = abs, st.Size()
	res.DurationMS = float64(time.Since(start).Microseconds()) / 1000
	if *asJSON {
		return writeValue(stdout, stderr, res)
	}
	fmt.Fprintf(stdout, "built %s (%s, %s/%s, CGO_ENABLED=0) in %s\n", out, humanSize(res.SizeBytes), res.OS, res.Arch, time.Since(start).Round(time.Millisecond))
	return 0
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}

// hasCodegenInputs reports whether the app has templates, or the module
// and command layout that fletch gen writes code for.
func hasCodegenInputs() bool {
	for _, d := range []string{"modules", "commands"} {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			return true
		}
	}
	found := false
	_ = filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil || found {
			return filepath.SkipAll
		}
		if d.IsDir() {
			if n := d.Name(); n != "." && (strings.HasPrefix(n, ".") || n == "node_modules" || n == "vendor") {
				return filepath.SkipDir
			}
			return nil
		}
		if ext := filepath.Ext(path); ext == ".crest" || ext == ".fletch" {
			found = true
		}
		return nil
	})
	return found
}

// appBinaryName names the binary after the main package's directory, else
// the app's directory.
func appBinaryName(pkg string) string {
	if pkg != "" && pkg != "." {
		return filepath.Base(filepath.FromSlash(pkg))
	}
	wd, err := os.Getwd()
	if err != nil {
		return "app"
	}
	return filepath.Base(wd)
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGT"[exp])
}
