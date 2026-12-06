package runner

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
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"fletch.page/ax"
)

// inspectSections are the sections of `fletch ax inspect` that come from
// the app's report.
var inspectSections = []string{"subsystems", "routes", "live", "components", "jobs", "pubsub", "storage", "config", "assets", "images", "elements", "commands", "admin", "hosts", "db_connections"}

// axInspectSections are every section of `fletch ax inspect`.
var axInspectSections = slices.Concat([]string{"all"}, inspectSections, staticSections)

func unknownSectionError(section string) *ax.ToolError {
	return &ax.ToolError{Code: "bad_arguments", Message: fmt.Sprintf("unknown section %q", section), Hint: "valid sections: " + strings.Join(axInspectSections, ", ")}
}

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
		return p == fletchModule || strings.HasPrefix(p, fletchModule+"/") || isLegacyFletchModule(p)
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
		return "", newGoBuildFailure(".", err, out.Bytes())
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
		v.report = newApp().Inspect()
		v.routes, v.components = v.report.Routes, v.report.Live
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
	v.report.Routes, v.report.Live = v.routes, v.components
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

// inspectSection returns one section of the report, or the overview for
// "" and "all".
func inspectSection(rep ax.InspectReport, section string) (any, error) {
	switch section {
	case "", "all":
		return inspectOverviewOf(context.Background(), rep), nil
	case "subsystems":
		return rep.Subsystems, nil
	case "routes":
		return orEmpty(rep.Routes), nil
	case "live", "components":
		return orEmpty(rep.Live), nil
	case "jobs":
		return jobsFromReport(rep), nil
	case "pubsub":
		return pubsubFromReport(rep), nil
	case "assets":
		return rep.Assets, nil
	case "images":
		return rep.Images, nil
	case "elements":
		return rep.Elements, nil
	case "commands":
		return orEmpty(rep.Commands), nil
	case "config":
		if rep.Config == nil {
			return ax.ConfigInspect{LoadedFiles: []string{}, Entries: []ax.ConfigEntry{}}, nil
		}
		return rep.Config, nil
	case "storage":
		return storageFromReport(rep), nil
	case "admin":
		return orEmpty(rep.Admin), nil
	case "hosts":
		return hostsFromReport(rep), nil
	case "db_connections":
		return orEmpty(rep.DBConnections), nil
	}
	return nil, unknownSectionError(section)
}

func orEmpty[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func sortedStrings(s []string) []string {
	out := slices.Clone(orEmpty(s))
	slices.Sort(out)
	return out
}

// hostsFromReport is the hosts section; an app without Host groups
// reports it disabled.
func hostsFromReport(rep ax.InspectReport) ax.HostsInspect {
	if rep.Hosts != nil {
		h := *rep.Hosts
		h.Groups = orEmpty(h.Groups)
		h.Forwarded.Trusted = orEmpty(h.Forwarded.Trusted)
		return h
	}
	return ax.HostsInspect{Fallthrough: true, Groups: []ax.HostGroupInspect{}, Forwarded: ax.ForwardedInspect{Trusted: []string{}}, Ask: ax.AskInspect{Path: "/_fletch/tls/ask", HostAgnostic: true}}
}

// jobsFromReport is the jobs section, built from the queue subsystem when
// the app's Fletch predates the section.
func jobsFromReport(rep ax.InspectReport) ax.JobsInspect {
	if rep.Jobs != nil {
		return *rep.Jobs
	}
	qi := rep.Subsystems["quiver"]
	return ax.JobsInspect{Provider: qi.Provider, Settings: qi.Settings, Capabilities: sortedStrings(qi.Capabilities), Kinds: []string{}, Schedules: []ax.ScheduleInspect{}}
}

// pubsubFromReport is the pubsub section, built from the pubsub subsystem
// when the app's Fletch predates the section.
func pubsubFromReport(rep ax.InspectReport) ax.PubSubInspect {
	if rep.PubSub != nil {
		return *rep.PubSub
	}
	pi := rep.Subsystems["pubsub"]
	return ax.PubSubInspect{Provider: pi.Provider, Settings: pi.Settings, Capabilities: sortedStrings(pi.Capabilities), Topics: sortedStrings(pi.Topics), Groups: sortedStrings(pi.Groups)}
}

// inspectOverview is `fletch ax inspect --json` with no section: the app's
// report plus every section, each key always present. Modules and Schema
// come from the source tree; they are empty and null outside a modular app.
type inspectOverview struct {
	ax.InspectReport
	Routes  []ax.RouteInfo     `json:"routes"`
	Live    []ax.ComponentInfo `json:"live"`
	Jobs    ax.JobsInspect     `json:"jobs"`
	PubSub  ax.PubSubInspect   `json:"pubsub"`
	Storage ax.StorageInspect  `json:"storage"`
	Config  ax.ConfigInspect   `json:"config"`
	Modules []moduleReport     `json:"modules"`
	Schema  *schemaResult      `json:"schema"`
}

func inspectOverviewOf(ctx context.Context, rep ax.InspectReport) inspectOverview {
	o := inspectOverview{
		InspectReport: rep,
		Routes:        orEmpty(rep.Routes),
		Live:          orEmpty(rep.Live),
		Jobs:          jobsFromReport(rep),
		PubSub:        pubsubFromReport(rep),
		Storage:       storageFromReport(rep),
		Config:        ax.ConfigInspect{LoadedFiles: []string{}, Entries: []ax.ConfigEntry{}},
		Modules:       []moduleReport{},
	}
	if rep.Storage != nil {
		o.Storage = *rep.Storage
		o.Storage.Disks = orEmpty(o.Storage.Disks)
	}
	if rep.Config != nil {
		o.Config = *rep.Config
	}
	if mods, err := inspectModules("."); err == nil {
		o.Modules = orEmpty(mods)
	}
	if sch, err := loadSchema(ctx, ""); err == nil {
		o.Schema = &sch
	}
	return o
}

// runAxInspect is `fletch ax inspect [section] [--json]`. Without --json
// it prints text; with it, only JSON, and failures as
// {"error":{"code","message","hint"}} on stdout.
func runAxInspect(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("ax inspect", stderr)
	fl.SetOutput(io.Discard)
	asJSON := fl.Bool("json", false, "print JSON")
	if err := fl.Parse(interspersed(args, "json")); err != nil || fl.NArg() > 1 {
		return inspectFail(stdout, stderr, *asJSON, 2, &ax.ToolError{Code: "bad_arguments", Message: "usage: fletch ax inspect [section] [--json]", Hint: "valid sections: " + strings.Join(axInspectSections, ", ")})
	}
	section := fl.Arg(0)
	if section != "" && !slices.Contains(axInspectSections, section) {
		return inspectFail(stdout, stderr, *asJSON, 2, unknownSectionError(section))
	}
	v, err := axInspectValue(ctx, section, stderr)
	if err != nil {
		return inspectFail(stdout, stderr, *asJSON, 1, err)
	}
	if *asJSON {
		return writeValue(stdout, stderr, v)
	}
	printSection(stdout, v)
	return 0
}

// axInspectValue answers one section, or the overview for "" and "all".
func axInspectValue(ctx context.Context, section string, stderr io.Writer) (any, error) {
	if isStaticSection(section) {
		return staticSection(ctx, section)
	}
	if section == "storage" {
		return storageSection(ctx, stderr)
	}
	app, err := loadApp(ctx, stderr)
	if err != nil {
		return nil, err
	}
	rep := app.report
	if rep.Config == nil && (section == "" || section == "all" || section == "config") {
		rep.Config = fallbackConfigInspect()
	}
	if !app.fromApp {
		if st, err := staticStorageSection(io.Discard); err == nil {
			si := rep.Subsystems["storage"]
			si.Default, si.Disks = st.Default, st.Disks
			for _, d := range st.Disks {
				if d.Default && d.Provider != "" {
					si.Provider, si.Settings = d.Provider, d.Settings
				}
			}
			rep.Subsystems["storage"] = si
			rep.Storage = &st
		}
	}
	if section == "" || section == "all" {
		return inspectOverviewOf(ctx, rep), nil
	}
	return inspectSection(rep, section)
}

// inspectFail reports err: as JSON on stdout with --json, else on stderr.
func inspectFail(stdout, stderr io.Writer, asJSON bool, code int, err error) int {
	if asJSON {
		writeJSONError(stdout, "inspect_failed", err)
	} else {
		fmt.Fprintln(stderr, "fletch ax inspect:", err)
	}
	return code
}

// writeJSONError writes {"error":{"code","message","hint"}}: err itself
// when it is an *ax.ToolError, else err's text under code.
func writeJSONError(w io.Writer, code string, err error) {
	te, ok := errors.AsType[*ax.ToolError](err)
	if !ok {
		te = &ax.ToolError{Code: code, Message: err.Error()}
	}
	b, _ := marshalJSON(map[string]*ax.ToolError{"error": te})
	fmt.Fprintf(w, "%s\n", b)
}

// printSection prints a section's value as text.
func printSection(w io.Writer, v any) {
	switch x := v.(type) {
	case inspectOverview:
		printOverview(w, x)
	case map[string]ax.SubsystemInfo:
		for _, name := range slices.Sorted(maps.Keys(x)) {
			fmt.Fprintf(w, "%-14s %s\n", name, x[name].Provider)
			for _, k := range sortedKeys(x[name].Settings) {
				fmt.Fprintf(w, "    %s=%s\n", k, x[name].Settings[k])
			}
		}
	case []ax.RouteInfo:
		if len(x) == 0 {
			fmt.Fprintln(w, "no routes")
		}
		hosted := slices.ContainsFunc(x, func(r ax.RouteInfo) bool { return r.Host != "" })
		for _, r := range x {
			if hosted {
				fmt.Fprintf(w, "%-7s %-24s %-32s %s\n", r.Method, r.Host, r.Pattern, r.Name)
				continue
			}
			fmt.Fprintf(w, "%-7s %-32s %s\n", r.Method, r.Pattern, r.Name)
		}
	case ax.HostsInspect:
		printHostsInspect(w, x)
	case []ax.ComponentInfo:
		if len(x) == 0 {
			fmt.Fprintln(w, "no Live pages")
		}
		for _, c := range x {
			fmt.Fprintf(w, "%-24s %-6s %s%s\n", c.Name, c.Kind, c.Path, c.Package)
		}
	case ax.JobsInspect:
		fmt.Fprintf(w, "queue: %s\nkinds: %s\n", x.Provider, orNone(x.Kinds))
		for _, s := range x.Schedules {
			fmt.Fprintf(w, "schedule %s: %s -> %s\n", s.Name, s.Spec, s.Kind)
		}
	case ax.PubSubInspect:
		fmt.Fprintf(w, "broker: %s\ncapabilities: %s\ntopics: %s\ngroups: %s\n", x.Provider, orNone(x.Capabilities), orNone(x.Topics), orNone(x.Groups))
	case ax.StorageInspect:
		printStorage(w, x)
	case ax.ConfigInspect:
		printConfigInspect(w, &x)
	case *ax.ConfigInspect:
		printConfigInspect(w, x)
	case []ax.CommandInspect:
		for _, c := range x {
			fmt.Fprintf(w, "%-14s %s\n", c.Name, c.Summary)
		}
	case []ax.ElementInspect:
		for _, e := range x {
			fmt.Fprintf(w, "<%s> %s (%s)\n", e.Tag, e.Mode, e.Source)
		}
	case *ax.AssetsInspect:
		if x == nil {
			fmt.Fprintln(w, "no asset pipeline")
			return
		}
		fmt.Fprintf(w, "transformers: %s\nprecompress: %s\ncdn: %s\nsri: %s\nmanifest entries: %d\n", orNone(x.Transformers), orNone(x.Precompress), orDash(x.CDN), orDash(x.SRI), x.Manifest.Entries)
	case *ax.ImagesInspect:
		if x == nil {
			fmt.Fprintln(w, "no image service")
			return
		}
		fmt.Fprintf(w, "formats: %s\nsources: %s\nsigned transforms: %t\nmax pixels: %d\n", orNone(x.Formats), orNone(x.Sources), x.SignedTransforms, x.MaxPixels)
		for _, p := range x.Presets {
			fmt.Fprintf(w, "preset %s: widths %v %s\n", p.Name, p.Widths, p.Fit)
		}
	case []ax.AdminPanelInspect:
		printAdminInspect(w, x)
	case []moduleReport, schemaResult:
		printStaticSection(w, "", x)
	case jsonRaw:
		printOpenAPIText(w, x)
	default:
		writeValue(w, io.Discard, v)
	}
}

func printOpenAPIText(w io.Writer, raw jsonRaw) {
	var doc struct {
		OpenAPI string `json:"openapi"`
		Info    struct {
			Title   string `json:"title"`
			Version string `json:"version"`
		} `json:"info"`
		Paths      map[string]map[string]any `json:"paths"`
		Components struct {
			Schemas map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		fmt.Fprintln(w, string(raw))
		return
	}
	title := doc.Info.Title
	if doc.Info.Version != "" {
		if title != "" {
			title += " " + doc.Info.Version
		} else {
			title = doc.Info.Version
		}
	}
	if title != "" {
		fmt.Fprintf(w, "openapi %s (%s)\n", doc.OpenAPI, title)
	} else {
		fmt.Fprintf(w, "openapi %s\n", doc.OpenAPI)
	}
	paths := make([]string, 0, len(doc.Paths))
	for p := range doc.Paths {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	if len(paths) == 0 {
		fmt.Fprintln(w, "paths: none")
	} else {
		fmt.Fprintf(w, "paths (%d):\n", len(paths))
		for _, p := range paths {
			methods := make([]string, 0, len(doc.Paths[p]))
			for m := range doc.Paths[p] {
				methods = append(methods, strings.ToUpper(m))
			}
			slices.Sort(methods)
			for _, m := range methods {
				fmt.Fprintf(w, "  %-7s %s\n", m, p)
			}
		}
	}
	schemas := make([]string, 0, len(doc.Components.Schemas))
	for s := range doc.Components.Schemas {
		schemas = append(schemas, s)
	}
	slices.Sort(schemas)
	if len(schemas) > 0 {
		fmt.Fprintf(w, "schemas (%d): %s\n", len(schemas), strings.Join(schemas, ", "))
	}
}

func printConfigInspect(w io.Writer, c *ax.ConfigInspect) {
	fmt.Fprintf(w, "env %s; files: %s\n", c.Env, orNone(c.LoadedFiles))
	for _, e := range c.Entries {
		fmt.Fprintf(w, "  %-32s %-24s %s\n", e.Path, e.Value, e.Source)
	}
}

func printOverview(w io.Writer, o inspectOverview) {
	fmt.Fprintf(w, "fletch %s\n\nsubsystems:\n", o.Fletch)
	for _, name := range slices.Sorted(maps.Keys(o.Subsystems)) {
		fmt.Fprintf(w, "  %-14s %s\n", name, o.Subsystems[name].Provider)
	}
	live := make([]string, 0, len(o.Live))
	for _, c := range o.Live {
		live = append(live, c.Name)
	}
	fmt.Fprintf(w, "\nroutes: %d\nlive: %s\njobs: %s\npubsub topics: %s\n", len(o.Routes), orNone(live), orNone(o.Jobs.Kinds), orNone(o.PubSub.Topics))
	if len(o.Storage.Disks) > 0 {
		fmt.Fprintf(w, "\nstorage (default %s):\n", o.Storage.Default)
		printDisks(w, o.Storage.Default, o.Storage.Disks)
	}
	secrets := 0
	for _, e := range o.Config.Entries {
		if e.Secret {
			secrets++
		}
	}
	fmt.Fprintf(w, "\nconfig: env %s, %d entries (%d secret), %d files\n", orDash(o.Config.Env), len(o.Config.Entries), secrets, len(o.Config.LoadedFiles))
	if len(o.Modules) > 0 {
		fmt.Fprintln(w, "\nmodules:")
		for _, m := range o.Modules {
			fmt.Fprintf(w, "  %-14s tables %s; jobs %s; topics %s\n", m.Name, orNone(m.Tables), orNone(m.Jobs), orNone(m.Topics))
		}
	}
	if o.Schema != nil {
		fmt.Fprintf(w, "\nschema: %d tables from %s\n", len(o.Schema.Tables), o.Schema.File)
	}
	fmt.Fprintln(w, "\nelements:")
	for _, e := range o.Elements {
		fmt.Fprintf(w, "  <%s> %s (%s)\n", e.Tag, e.Mode, e.Source)
	}
	if len(o.Commands) > 0 {
		fmt.Fprintln(w, "\ncommands:")
		for _, c := range o.Commands {
			fmt.Fprintf(w, "  %-14s %s\n", c.Name, c.Summary)
		}
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// printHostsInspect prints the host groups in precedence order, then the
// fallthrough mode, forwarded-header trust, and the ask endpoint.
func printHostsInspect(w io.Writer, h ax.HostsInspect) {
	if !h.Enabled {
		fmt.Fprintln(w, "no Host groups")
	}
	for i, g := range h.Groups {
		fmt.Fprintf(w, "%d. %-32s %-6s %d routes\n", i+1, g.Pattern, g.Kind, g.Routes)
	}
	fmt.Fprintf(w, "fallthrough: %t\n", h.Fallthrough)
	if h.Forwarded.Enabled {
		fmt.Fprintf(w, "forwarded: proto=%t host=%t trusted=%s\n", h.Forwarded.Proto, h.Forwarded.Host, orNone(h.Forwarded.Trusted))
	} else {
		fmt.Fprintln(w, "forwarded: off")
	}
	switch {
	case !h.Ask.Registered:
		fmt.Fprintf(w, "ask %s: not registered\n", h.Ask.Path)
	case h.Ask.HostAgnostic:
		fmt.Fprintf(w, "ask %s: registered, host-agnostic\n", h.Ask.Path)
	default:
		fmt.Fprintf(w, "ask %s: registered inside host %s\n", h.Ask.Path, h.Ask.Host)
	}
}

// printAdminInspect prints each panel's resources, pages, and widgets.
func printAdminInspect(w io.Writer, panels []ax.AdminPanelInspect) {
	if len(panels) == 0 {
		fmt.Fprintln(w, "no admin panels")
		return
	}
	for _, p := range panels {
		fmt.Fprintf(w, "panel %s at %s (access %s)\n", orDash(p.ID), p.Path, orDash(p.Access))
		for _, r := range p.Resources {
			var acts []string
			for _, a := range r.Actions {
				acts = append(acts, a.Key+"("+a.Mode+")")
			}
			fmt.Fprintf(w, "  resource %-20s %-24s %d fields, actions: %s\n", r.Slug, r.Repo, len(r.Fields), orNone(acts))
			for _, pg := range r.Pages {
				fmt.Fprintf(w, "    record page %s %s\n", pg.Slug, pg.Path)
			}
		}
		for _, pg := range p.Pages {
			fmt.Fprintf(w, "  page %-24s %s\n", pg.Slug, pg.Path)
		}
		for _, wd := range p.Widgets {
			fmt.Fprintf(w, "  widget %-22s %s\n", wd.Key, wd.Kind)
		}
		for _, d := range p.Diagnostics {
			fmt.Fprintf(w, "  %s %s: %s\n", d.Severity, d.Code, d.Message)
		}
	}
}
