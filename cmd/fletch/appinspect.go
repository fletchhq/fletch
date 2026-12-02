package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ax"
)

// inspectSections are the sections of `fletch ax inspect`.
var inspectSections = []string{"subsystems", "assets", "images", "elements"}

// appSource describes the app in the working directory.
type appSource int

const (
	// noApp: no go.mod and main.go here; the CLI reports its own defaults.
	noApp appSource = iota
	// inspectableApp: main.go calls HandleInspectFlag.
	inspectableApp
	// opaqueApp: an app whose main does not answer --fletch-inspect.
	opaqueApp
)

func detectApp() appSource {
	if _, err := os.Stat("go.mod"); err != nil {
		return noApp
	}
	b, err := os.ReadFile("main.go")
	if err != nil {
		return noApp
	}
	if bytes.Contains(b, []byte("HandleInspectFlag")) {
		return inspectableApp
	}
	return opaqueApp
}

var errOpaqueApp = &ax.ToolError{
	Code:    "app_not_inspectable",
	Message: "main.go does not call HandleInspectFlag, so the app cannot be inspected without starting it",
	Hint:    "call app.HandleInspectFlag(os.Args[1:], os.Stdout) in main before serving, and return when it reports true",
}

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// ensureAppBinary builds the app into .fletch/bin/app, reusing the binary
// while no Go source, go.mod, go.sum, or the Go version changed.
func ensureAppBinary(ctx context.Context, stderr io.Writer) (string, error) {
	bin := filepath.Join(".fletch", "bin", exeName("app"))
	key, err := sourceKey(ctx, ".")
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
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("building the app: %v\n%s", err, out.Bytes())
	}
	// go build may have updated go.mod or go.sum; key the binary on what it
	// was built from.
	if key, err = sourceKey(ctx, "."); err != nil {
		return "", err
	}
	return bin, os.WriteFile(keyFile, []byte(key), 0o644)
}

// sourceKey hashes the Go version, go.mod, go.sum, and every non-test .go
// file under dir outside dot directories, vendor, and testdata.
func sourceKey(ctx context.Context, dir string) (string, error) {
	ver, err := exec.CommandContext(ctx, "go", "env", "GOVERSION").Output()
	if err != nil {
		return "", fmt.Errorf("go env GOVERSION: %w", err)
	}
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00", bytes.TrimSpace(ver))
	files, err := goSources(dir)
	if err != nil {
		return "", err
	}
	files = append(files, filepath.Join(dir, "go.mod"), filepath.Join(dir, "go.sum"))
	for _, name := range files {
		b, err := os.ReadFile(name)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		fmt.Fprintf(h, "%s:%d:%s\x00", filepath.ToSlash(name), len(b), b)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// skipDir reports whether a walk of the app should not enter d.
func skipDir(root, p string, d fs.DirEntry) bool {
	if p == root {
		return false
	}
	name := d.Name()
	return strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata" || name == "node_modules"
}

func goSources(dir string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir(dir, p, d) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
			files = append(files, p)
		}
		return nil
	})
	slices.Sort(files)
	return files, err
}

// runInspect runs the app binary with --fletch-inspect and decodes its
// JSON. The flag never starts the server; the timeout guards against a
// main that ignores it anyway.
func runInspect(ctx context.Context, bin, section string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"--fletch-inspect"}
	if section != "" {
		args = append(args, section)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s --fletch-inspect: %v\n%s", bin, err, stderr.Bytes())
	}
	if err := json.Unmarshal(stdout.Bytes(), v); err != nil {
		return fmt.Errorf("%s --fletch-inspect printed no inspect JSON: %v", bin, err)
	}
	return nil
}

// appView is what the CLI knows about the app in the working directory.
type appView struct {
	report     ax.InspectReport
	routes     []ax.RouteInfo
	components []ax.ComponentInfo
	// fromApp is false when there is no app here and the report is the
	// CLI's own defaults.
	fromApp bool
}

// loadApp builds and inspects the app in the working directory, or, with
// no app here, reports the CLI's defaults. Elements always come from the
// compiler that `fletch gen` uses.
func loadApp(ctx context.Context, stderr io.Writer) (*appView, error) {
	var v appView
	switch detectApp() {
	case opaqueApp:
		return nil, errOpaqueApp
	case inspectableApp:
		bin, err := ensureAppBinary(ctx, stderr)
		if err != nil {
			return nil, err
		}
		if err := runInspect(ctx, bin, "", &v.report); err != nil {
			return nil, err
		}
		if err := runInspect(ctx, bin, "routes", &v.routes); err != nil {
			return nil, err
		}
		if err := runInspect(ctx, bin, "components", &v.components); err != nil {
			return nil, err
		}
		v.fromApp = true
	default:
		reg := newApp().Registry()
		v.report, v.routes, v.components = reg.Report(), reg.Routes(), reg.Components()
	}
	elements, err := compilerElements(ctx, stderr, v.report.Elements)
	if err != nil {
		return nil, err
	}
	v.report.Elements = elements
	if v.routes == nil {
		v.routes = []ax.RouteInfo{}
	}
	if v.components == nil {
		v.components = []ax.ComponentInfo{}
	}
	return &v, nil
}

// compilerElements lists the elements templates can use: the specs of
// .fletch/bin/compiler describe --json with fletch.plugins.go, else the
// built-ins. Sources come from the app's own registrations when it has the
// same tag.
func compilerElements(ctx context.Context, stderr io.Writer, fromApp []ax.ElementInspect) ([]ax.ElementInspect, error) {
	if _, err := os.Stat(pluginsFile); errors.Is(err, fs.ErrNotExist) {
		return newApp().Registry().Elements(), nil
	}
	bin, err := ensureCompiler(ctx, stderr)
	if err != nil {
		return nil, err
	}
	var stdout, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "describe", "--json")
	cmd.Stdout, cmd.Stderr = &stdout, &errOut
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s describe: %v\n%s", bin, err, errOut.Bytes())
	}
	var specs []struct {
		Tag         string           `json:"tag"`
		Description string           `json:"description"`
		RawBody     bool             `json:"raw_body"`
		Mode        string           `json:"mode"`
		Attrs       []ax.AttrInspect `json:"attrs"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &specs); err != nil {
		return nil, fmt.Errorf("%s describe printed no element specs: %v", bin, err)
	}
	out := make([]ax.ElementInspect, 0, len(specs))
	for _, s := range specs {
		e := ax.ElementInspect{Tag: s.Tag, Mode: s.Mode, RawBody: s.RawBody, Description: s.Description, Attrs: s.Attrs}
		if e.Attrs == nil {
			e.Attrs = []ax.AttrInspect{}
		}
		if i := slices.IndexFunc(fromApp, func(a ax.ElementInspect) bool { return a.Tag == s.Tag }); i >= 0 {
			e.Source = fromApp[i].Source
		}
		out = append(out, e)
	}
	slices.SortFunc(out, func(a, b ax.ElementInspect) int { return strings.Compare(a.Tag, b.Tag) })
	return out, nil
}

// inspectSection returns one section of the report, or all of it.
func inspectSection(rep ax.InspectReport, section string) (any, error) {
	switch section {
	case "", "all":
		return rep, nil
	case "subsystems":
		return rep.Subsystems, nil
	case "assets":
		return rep.Assets, nil
	case "images":
		return rep.Images, nil
	case "elements":
		return rep.Elements, nil
	}
	return nil, &ax.ToolError{Code: "bad_arguments", Message: "unknown section " + section, Hint: "one of all, " + strings.Join(inspectSections, ", ")}
}
