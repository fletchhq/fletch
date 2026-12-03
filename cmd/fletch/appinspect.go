package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ax"
)

// inspectSections are the sections of `fletch ax inspect`.
var inspectSections = []string{"subsystems", "assets", "images", "elements", "commands", "config", "storage"}

// appSource describes the app in the working directory.
type appSource int

const (
	// noApp: no go.mod, a go.mod that does not depend on Fletch, or no main
	// package here; the CLI reports its own defaults.
	noApp appSource = iota
	// inspectableApp: the main package calls HandleInspectFlag.
	inspectableApp
	// cliApp: the main package runs App.RunCLI or App.Main, which answer
	// --fletch-inspect and --fletch-commands and run the app's commands.
	cliApp
	// opaqueApp: an app whose main does not answer --fletch-inspect.
	opaqueApp
)

// answersInspect reports whether the app's binary answers --fletch-inspect.
func (s appSource) answersInspect() bool { return s == inspectableApp || s == cliApp }

// detectApp finds the app's main package (see mainPackage) and reports
// whether it runs the app's command line or at least answers
// --fletch-inspect. pkg is the package to build, such as "." or
// "./cmd/taskflow".
func detectApp() (src appSource, pkg string, err error) {
	gomod, err := os.ReadFile("go.mod")
	if err != nil || !dependsOnFletch(gomod) {
		return noApp, "", nil
	}
	pkg, files, err := mainPackage()
	if err != nil || pkg == "" {
		return noApp, "", err
	}
	src = opaqueApp
	fset := token.NewFileSet()
	for _, f := range files {
		switch appCalls(fset, f) {
		case cliApp:
			return cliApp, pkg, nil
		case inspectableApp:
			src = inspectableApp
		}
	}
	return src, pkg, nil
}

// dependsOnFletch reports whether go.mod declares a Fletch module or
// requires one. It keeps fletch from building and running a Go program that
// only happens to call something.Main(ctx).
func dependsOnFletch(gomod []byte) bool {
	isFletch := func(p string) bool {
		if u, err := strconv.Unquote(p); err == nil {
			p = u
		}
		return p == fletchModule || strings.HasPrefix(p, fletchModule+"/")
	}
	inRequire := false
	for line := range strings.Lines(string(gomod)) {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 0:
		case inRequire:
			if f[0] == ")" {
				inRequire = false
			} else if isFletch(f[0]) {
				return true
			}
		case f[0] == "module" && len(f) >= 2:
			if isFletch(f[1]) {
				return true
			}
		case f[0] == "require" && len(f) >= 2:
			if f[1] == "(" {
				inRequire = true
			} else if isFletch(f[1]) {
				return true
			}
		}
	}
	return false
}

// appCalls classifies one file of the main package by its calls: a call
// .Main(x) or .RunCLI(x, y) makes it a cliApp, .HandleInspectFlag(x, y) an
// inspectableApp, whatever the receiver and argument expressions are. A
// file with syntax errors is judged by what parsed.
func appCalls(fset *token.FileSet, name string) appSource {
	f, _ := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
	if f == nil {
		return opaqueApp
	}
	src := opaqueApp
	ast.Inspect(f, func(n ast.Node) bool {
		if src == cliApp {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		switch {
		case sel.Sel.Name == "Main" && len(call.Args) == 1,
			sel.Sel.Name == "RunCLI" && len(call.Args) == 2:
			src = cliApp
		case sel.Sel.Name == "HandleInspectFlag" && len(call.Args) == 2:
			src = inspectableApp
		}
		return true
	})
	return src
}

// mainPackage returns the app's main package and its Go files: the root
// when it is package main, else the one main package under ./cmd, or, when
// there are several, the one named after the last element of the module
// path. pkg is "" when there is none.
func mainPackage() (pkg string, files []string, err error) {
	bctx := build.Default
	bctx.CgoEnabled = false
	mainFiles := func(dir string) []string {
		p, err := bctx.ImportDir(dir, 0)
		if err != nil || p.Name != "main" {
			return nil
		}
		out := make([]string, len(p.GoFiles))
		for i, f := range p.GoFiles {
			out[i] = filepath.Join(dir, f)
		}
		return out
	}
	if files := mainFiles("."); files != nil {
		return ".", files, nil
	}
	entries, _ := os.ReadDir("cmd")
	var names []string
	byName := map[string][]string{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if files := mainFiles(filepath.Join("cmd", e.Name())); files != nil {
			names = append(names, e.Name())
			byName[e.Name()] = files
		}
	}
	switch len(names) {
	case 0:
		return "", nil, nil
	case 1:
		return "./cmd/" + names[0], byName[names[0]], nil
	}
	if mod, err := modulePath(); err == nil {
		if files, ok := byName[path.Base(mod)]; ok {
			return "./cmd/" + path.Base(mod), files, nil
		}
	}
	return "", nil, &ax.ToolError{
		Code:    "app_ambiguous",
		Message: "the root is not package main and ./cmd holds several main packages: " + strings.Join(names, ", "),
		Hint:    "name the app's command directory after the module (cmd/<module name>), or put its main package in the root",
	}
}

func opaqueAppError(pkg string) *ax.ToolError {
	return &ax.ToolError{
		Code:    "app_not_inspectable",
		Message: "the main package " + pkg + " does not call App.Main, App.RunCLI, or HandleInspectFlag, so the app cannot be inspected without starting it",
		Hint:    "end main with app.Main(context.Background()), or call app.HandleInspectFlag(os.Args[1:], os.Stdout) before serving and return when it reports true",
	}
}

func exeName(name string) string {
	if runtime.GOOS == "windows" {
		return name + ".exe"
	}
	return name
}

// ensureAppBinary builds the main package pkg into .fletch/bin/app,
// reusing the binary while pkg, the Go sources, go.mod, go.sum, and the Go
// version are unchanged.
func ensureAppBinary(ctx context.Context, stderr io.Writer, pkg string) (string, error) {
	bin := filepath.Join(".fletch", "bin", exeName("app"))
	key, err := sourceKey(ctx, ".")
	if err != nil {
		return "", err
	}
	key = pkg + "\x00" + key
	keyFile := bin + ".key"
	if old, err := os.ReadFile(keyFile); err == nil && string(old) == key {
		if _, err := os.Stat(bin); err == nil {
			return bin, nil
		}
	}
	fmt.Fprintln(stderr, "fletch: building", bin)
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, pkg)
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
	key = pkg + "\x00" + key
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
	return runInspectEnv(ctx, bin, section, nil, v)
}

// inspectError is a failed --fletch-inspect run: the exit error and what
// the app wrote to stderr.
type inspectError struct {
	Bin    string
	Err    error
	Stderr string
}

func (e *inspectError) Error() string {
	return fmt.Sprintf("%s --fletch-inspect: %v\n%s", e.Bin, e.Err, e.Stderr)
}

// runInspectEnv is runInspect with extra environment variables for the app,
// such as FLETCH_ENV.
func runInspectEnv(ctx context.Context, bin, section string, env []string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"--fletch-inspect"}
	if section != "" {
		args = append(args, section)
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	if err := cmd.Run(); err != nil {
		return &inspectError{Bin: bin, Err: err, Stderr: stderr.String()}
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
	src, pkg, err := detectApp()
	if err != nil {
		return nil, err
	}
	switch src {
	case opaqueApp:
		return nil, opaqueAppError(pkg)
	case inspectableApp, cliApp:
		bin, err := ensureAppBinary(ctx, stderr, pkg)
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
		Prefix      bool             `json:"prefix"`
		Version     string           `json:"version"`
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
		e := ax.ElementInspect{Tag: s.Tag, Prefix: s.Prefix, Version: s.Version, Mode: s.Mode, RawBody: s.RawBody, Description: s.Description, Attrs: s.Attrs}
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
	case "commands":
		if rep.Commands == nil {
			return []ax.CommandInspect{}, nil
		}
		return rep.Commands, nil
	case "config":
		if rep.Config == nil {
			return ax.ConfigInspect{LoadedFiles: []string{}, Entries: []ax.ConfigEntry{}}, nil
		}
		return rep.Config, nil
	case "storage":
		return storageFromReport(rep), nil
	}
	return nil, &ax.ToolError{Code: "bad_arguments", Message: "unknown section " + section, Hint: "one of all, " + strings.Join(inspectSections, ", ")}
}
