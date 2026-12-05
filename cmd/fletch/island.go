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
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/andybalholm/brotli"

	"github.com/fletchhq/fletch/ax"
)

// Tier 3 islands: small Go packages under islands/<name> that TinyGo
// compiles to WebAssembly. This file holds the three tools around them:
// the W0501 import guard, the codec generator, and the pinned build with
// its size budget.

// islandForbidden are the packages an island and everything it imports may
// not use. TinyGo builds them but their tests fail (fmt, encoding/json,
// reflect, regexp), or they drag in a server (net/http) or reflection-based
// templates.
var islandForbidden = []string{"fmt", "encoding/json", "reflect", "regexp", "net/http", "html/template", "text/template"}

type listedPackage struct {
	ImportPath string
	Standard   bool
	Dir        string
	GoFiles    []string
	Imports    []string
}

// checkIslands reports W0501 for every package that an island under
// root/islands imports, directly or through the standard library, that is
// or reaches a forbidden package.
func checkIslands(ctx context.Context, root string) ([]ax.Diagnostic, error) {
	entries, err := os.ReadDir(filepath.Join(root, "islands"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var diags []ax.Diagnostic
	seen := map[string]bool{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		for _, tc := range islandListContexts {
			pkgs, err := listIslandDeps(ctx, root, "./islands/"+e.Name(), tc)
			if err != nil {
				return nil, err
			}
			for _, d := range forbiddenImports(root, pkgs) {
				key := fmt.Sprintf("%s:%d:%s", d.File, d.Line, d.Message)
				if !seen[key] {
					seen[key] = true
					diags = append(diags, d)
				}
			}
		}
	}
	return diags, nil
}

type islandListContext struct {
	goos, goarch, tags string
}

// islandListContexts checks the exact TinyGo wasm-unknown target first
// (goos/goarch/build-tags from targets/wasm-unknown.json, without wasm),
// then scans wasm-tagged files separately so `wasm_unknown && !wasm` files
// are never hidden by the supplemental wasm scan.
var islandListContexts = []islandListContext{
	{goos: "linux", goarch: "arm", tags: "tinygo,tinygo.wasm,wasm_unknown"},
	{goos: "wasip1", goarch: "wasm", tags: "tinygo,wasm"},
}

// listIslandDeps lists the package and everything it imports under one
// TinyGo/wasm build context.
func listIslandDeps(ctx context.Context, root, pkg string, tc islandListContext) (map[string]*listedPackage, error) {
	cmd := exec.CommandContext(ctx, "go", "list", "-e", "-deps", "-tags", tc.tags,
		"-json=ImportPath,Standard,Dir,GoFiles,Imports", pkg)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+tc.goos, "GOARCH="+tc.goarch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go list %s: %v\n%s", pkg, err, strings.TrimSpace(stderr.String()))
	}
	pkgs := map[string]*listedPackage{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p listedPackage
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, err
		}
		pkgs[p.ImportPath] = &p
	}
	return pkgs, nil
}

func forbiddenImports(root string, pkgs map[string]*listedPackage) []ax.Diagnostic {
	if abs, err := filepath.Abs(root); err == nil {
		root = abs
	}
	if r, err := filepath.EvalSymlinks(root); err == nil {
		root = r
	}
	// reaches is the first forbidden package each package is or imports.
	reaches := map[string]string{}
	var reach func(path string, visiting map[string]bool) string
	reach = func(path string, visiting map[string]bool) string {
		if r, ok := reaches[path]; ok {
			return r
		}
		if slices.Contains(islandForbidden, path) {
			return path
		}
		p := pkgs[path]
		if p == nil || visiting[path] {
			return ""
		}
		visiting[path] = true
		r := ""
		for _, imp := range p.Imports {
			if r = reach(imp, visiting); r != "" {
				break
			}
		}
		delete(visiting, path)
		reaches[path] = r
		return r
	}

	var diags []ax.Diagnostic
	paths := make([]string, 0, len(pkgs))
	for path := range pkgs {
		paths = append(paths, path)
	}
	slices.Sort(paths)
	for _, path := range paths {
		p := pkgs[path]
		if p.Standard {
			continue
		}
		for _, name := range p.GoFiles {
			file := filepath.Join(p.Dir, name)
			fset := token.NewFileSet()
			f, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
			if err != nil {
				continue
			}
			for _, imp := range f.Imports {
				ip, err := strconv.Unquote(imp.Path.Value)
				if err != nil {
					continue
				}
				// A package of the app or a dependency is checked in its own right.
				if q := pkgs[ip]; q != nil && !q.Standard {
					continue
				}
				bad := reach(ip, map[string]bool{})
				if bad == "" {
					continue
				}
				pos := fset.Position(imp.Path.Pos())
				rel := file
				if real, err := filepath.EvalSymlinks(file); err == nil {
					file = real
				}
				if r, err := filepath.Rel(root, file); err == nil {
					rel = filepath.ToSlash(r)
				}
				msg := fmt.Sprintf("island code imports %s, which TinyGo cannot build reliably", ip)
				if bad != ip {
					msg = fmt.Sprintf("island code imports %s, which pulls in %s", ip, bad)
				}
				diags = append(diags, diag("W0501", ax.SeverityError, rel, pos.Line, pos.Column, msg,
					"islands and the packages they import avoid "+strings.Join(islandForbidden, ", ")+"; use strings, strconv, and the live/wasm codecs"))
			}
		}
	}
	return diags
}

// The pinned TinyGo. The Docker image is pinned by digest, so a release
// moves it with the live/client host glue, never separately.
const (
	pinnedTinyGoVersion = "0.45.0"
	pinnedTinyGoImage   = "tinygo/tinygo:0.45.0@sha256:55310a4043437608fe15e75b8dfbd4df2681664e9d563b38d3e9d60f138a1353"
)

// Island size budgets, in bytes of brotli-compressed WebAssembly.
const (
	islandBudgetTarget = 64 << 10
	islandBudgetWarn   = 100 << 10
	islandBudgetFail   = 200 << 10
)

// checkIslandBudget returns a W0502 warning above the warn line and a W0503
// error above the fail line. At or below the target it returns nothing.
func checkIslandBudget(name string, brotliBytes int) []ax.Diagnostic {
	file := "islands/" + name
	switch {
	case brotliBytes > islandBudgetFail:
		return []ax.Diagnostic{diag("W0503", ax.SeverityError, file, 0, 0,
			fmt.Sprintf("island %s is %d bytes brotli-compressed, over the %d-byte limit", name, brotliBytes, islandBudgetFail),
			"move the logic to the server or Tier 2, or cut imports; TinyGo islands are for small leaf logic")}
	case brotliBytes > islandBudgetWarn:
		return []ax.Diagnostic{diag("W0502", ax.SeverityWarning, file, 0, 0,
			fmt.Sprintf("island %s is %d bytes brotli-compressed, over the %d-byte warning line", name, brotliBytes, islandBudgetWarn),
			"the target is "+strconv.Itoa(islandBudgetTarget)+" bytes")}
	}
	return nil
}

// runner is how TinyGo is invoked: a local binary or the pinned image.
type runner struct {
	bin    string
	docker bool
}

func (r runner) String() string {
	if r.docker {
		return pinnedTinyGoImage
	}
	return r.bin
}

// resolveRunner picks the TinyGo to use. FLETCH_TINYGO names a binary; a
// tinygo on PATH is used only at the pinned version; otherwise the pinned
// Docker image runs it. FLETCH_TINYGO_SHA256, when set, must match the
// binary's checksum.
func resolveRunner(ctx context.Context) (runner, error) {
	if bin := os.Getenv("FLETCH_TINYGO"); bin != "" {
		if err := verifyTinyGo(ctx, bin); err != nil {
			return runner{}, err
		}
		return runner{bin: bin}, nil
	}
	if bin, err := exec.LookPath("tinygo"); err == nil && verifyTinyGo(ctx, bin) == nil {
		return runner{bin: bin}, nil
	}
	if _, err := exec.LookPath("docker"); err == nil {
		return runner{docker: true}, nil
	}
	return runner{}, fmt.Errorf("TinyGo %s not found: set FLETCH_TINYGO to its binary, install it, or install Docker to run %s", pinnedTinyGoVersion, pinnedTinyGoImage)
}

func verifyTinyGo(ctx context.Context, bin string) error {
	if want := os.Getenv("FLETCH_TINYGO_SHA256"); want != "" {
		b, err := os.ReadFile(bin)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		if !strings.EqualFold(hex.EncodeToString(sum[:]), want) {
			return fmt.Errorf("%s does not match FLETCH_TINYGO_SHA256", bin)
		}
	}
	out, err := exec.CommandContext(ctx, bin, "version").Output()
	if err != nil {
		return fmt.Errorf("%s version: %v", bin, err)
	}
	if f := strings.Fields(string(out)); len(f) < 3 || f[2] != pinnedTinyGoVersion {
		return fmt.Errorf("%s is %q; Fletch pins TinyGo %s", bin, strings.TrimSpace(string(out)), pinnedTinyGoVersion)
	}
	return nil
}

// islandBuild is one island build.
type islandBuild struct {
	// Root is the module directory that holds islands/<Name>.
	Root string
	Name string
	// Out is the .wasm file to write.
	Out string
	// Prod builds for size (-opt=z); otherwise for speed of rebuild (-opt=1).
	Prod bool
	// GC is TinyGo's -gc value. The default is conservative: wasm-unknown
	// defaults to leaking, which grows memory on every signal write.
	GC string
	// Cache names the Docker volume that keeps TinyGo's and Go's caches.
	Cache string
}

// tinygoArgs are the arguments after "tinygo", for the package at pkg and
// the output at out.
func (b islandBuild) tinygoArgs(pkg, out string) []string {
	opt := "-opt=1"
	if b.Prod {
		opt = "-opt=z"
	}
	gc := b.GC
	if gc == "" {
		gc = "conservative"
	}
	return []string{"build", "-o", out, "-target=wasm-unknown", "-no-debug", opt, "-panic=trap", "-gc=" + gc, pkg}
}

// dockerArgs runs TinyGo in the pinned image. The repository root (the
// nearest ancestor with go.work or .git) is mounted so replace directives
// that point outside the module resolve.
func (b islandBuild) dockerArgs(mount, outDir string) []string {
	rel, err := filepath.Rel(mount, b.Root)
	if err != nil || strings.HasPrefix(rel, "..") {
		mount, rel = b.Root, "."
	}
	args := []string{"run", "--rm",
		"-v", mount + ":/src",
		"-v", outDir + ":/out",
		"-w", "/src/" + filepath.ToSlash(rel),
		"-u", "0:0",
		"-e", "CGO_ENABLED=0",
		"-e", "GOWORK=off",
	}
	if b.Cache != "" {
		args = append(args, "-v", b.Cache+":/cache", "-e", "XDG_CACHE_HOME=/cache", "-e", "GOCACHE=/cache/go-build", "-e", "GOMODCACHE=/cache/mod")
	}
	args = append(args, pinnedTinyGoImage, "tinygo")
	return append(args, b.tinygoArgs("./islands/"+b.Name, "/out/"+filepath.Base(b.Out))...)
}

func repoRoot(dir string) string {
	for d := dir; ; d = filepath.Dir(d) {
		for _, marker := range []string{"go.work", ".git"} {
			if _, err := os.Stat(filepath.Join(d, marker)); err == nil {
				return d
			}
		}
		if filepath.Dir(d) == d {
			return dir
		}
	}
}

// islandResult is what a build produced.
type islandResult struct {
	Out      string
	Raw      int
	Brotli   int
	Duration time.Duration
	Runner   string
	Diags    []ax.Diagnostic
}

// buildIsland compiles islands/<Name> and measures the output. It returns
// the diagnostics of the size budget; a build failure is an error.
func buildIsland(ctx context.Context, b islandBuild, log io.Writer) (islandResult, error) {
	root, err := filepath.Abs(b.Root)
	if err != nil {
		return islandResult{}, err
	}
	b.Root = root
	out, err := filepath.Abs(b.Out)
	if err != nil {
		return islandResult{}, err
	}
	b.Out = out
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return islandResult{}, err
	}
	r, err := resolveRunner(ctx)
	if err != nil {
		return islandResult{}, err
	}
	var cmd *exec.Cmd
	if r.docker {
		mount, err := filepath.Abs(repoRoot(root))
		if err != nil {
			return islandResult{}, err
		}
		cmd = exec.CommandContext(ctx, "docker", b.dockerArgs(mount, filepath.Dir(out))...)
	} else {
		cmd = exec.CommandContext(ctx, r.bin, b.tinygoArgs("./islands/"+b.Name, out)...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOWORK=off")
	}
	cmd.Stdout, cmd.Stderr = log, log
	start := time.Now()
	if err := cmd.Run(); err != nil {
		return islandResult{}, fmt.Errorf("tinygo build %s (%s): %v", b.Name, r, err)
	}
	dur := time.Since(start)
	wasm, err := os.ReadFile(out)
	if err != nil {
		return islandResult{}, err
	}
	res := islandResult{Out: out, Raw: len(wasm), Brotli: brotliSize(wasm), Duration: dur, Runner: r.String()}
	res.Diags = checkIslandBudget(b.Name, res.Brotli)
	return res, nil
}

func brotliSize(b []byte) int {
	var buf bytes.Buffer
	w := brotli.NewWriterLevel(&buf, brotli.BestCompression)
	_, _ = w.Write(b)
	w.Close()
	return buf.Len()
}

// genCodec writes Go source for a fixed-layout live/wasm Codec of each named
// struct type in the package at dir, whose import path is importPath. The
// output is package outPkg and is the same bytes on every run. Supported
// field types are string, bool, int32, float64, and []string.
func genCodec(dir, importPath, outPkg string, types []string) ([]byte, error) {
	fset := token.NewFileSet()
	pkgs, err := parseGoDir(fset, dir, func(name string) bool { return !strings.HasSuffix(name, "_test.go") }, 0)
	if err != nil {
		return nil, err
	}
	var pkgName string
	var files []*ast.File
	for name, pf := range pkgs {
		if name != "main" {
			pkgName, files = name, pf
		}
	}
	if files == nil {
		return nil, fmt.Errorf("no package in %s", dir)
	}
	structs := map[string]*ast.StructType{}
	for _, f := range files {
		for _, decl := range f.Decls {
			if gd, ok := decl.(*ast.GenDecl); ok {
				for _, spec := range gd.Specs {
					if ts, ok := spec.(*ast.TypeSpec); ok {
						if st, ok := ts.Type.(*ast.StructType); ok {
							structs[ts.Name.Name] = st
						}
					}
				}
			}
		}
	}

	var b bytes.Buffer
	fmt.Fprintf(&b, "// Code generated by fletch island gen; DO NOT EDIT.\n\npackage %s\n\nimport (\n\t%q\n\t%q\n)\n", outPkg, "github.com/fletchhq/fletch/live/wasm", importPath)
	for _, tn := range types {
		st, ok := structs[tn]
		if !ok {
			return nil, fmt.Errorf("%s has no struct type %s", pkgName, tn)
		}
		var layout, enc, dec []string
		for _, field := range st.Fields.List {
			if len(field.Names) == 0 {
				return nil, fmt.Errorf("%s: embedded fields are not supported", tn)
			}
			kind, method, err := wireKind(field.Type)
			if err != nil {
				return nil, fmt.Errorf("%s: %v", tn, err)
			}
			for _, n := range field.Names {
				if !n.IsExported() {
					return nil, fmt.Errorf("%s.%s: unexported fields cannot cross the wire", tn, n.Name)
				}
				layout = append(layout, lowerFirst(n.Name)+":"+kind)
				enc = append(enc, fmt.Sprintf("e.%s(v.%s)", method, n.Name))
				dec = append(dec, fmt.Sprintf("v.%s = d.%s()", n.Name, method))
			}
		}
		full := pkgName + "." + tn
		fmt.Fprintf(&b, "\n// %sCodec is the fixed wire layout of %s.\nvar %sCodec = wasm.Codec[%s]{\n\tLayout: %q,\n\tEncode: func(e *wasm.Encoder, v %s) {\n", tn, full, tn, full, strings.Join(layout, ","), full)
		for _, s := range enc {
			fmt.Fprintf(&b, "\t\t%s\n", s)
		}
		fmt.Fprintf(&b, "\t},\n\tDecode: func(d *wasm.Decoder) %s {\n\t\tvar v %s\n", full, full)
		for _, s := range dec {
			fmt.Fprintf(&b, "\t\t%s\n", s)
		}
		fmt.Fprintf(&b, "\t\treturn v\n\t},\n}\n")
	}
	b.WriteString("\nfunc init() {\n")
	for _, tn := range types {
		fmt.Fprintf(&b, "\twasm.Register(%sCodec)\n", tn)
	}
	b.WriteString("}\n")
	return format.Source(b.Bytes())
}

// wireKind is the layout letter and the Encoder and Decoder method of a
// field type.
func wireKind(e ast.Expr) (kind, method string, err error) {
	switch t := e.(type) {
	case *ast.Ident:
		switch t.Name {
		case "string":
			return "s", "String", nil
		case "bool":
			return "b", "Bool", nil
		case "int32":
			return "i", "Int32", nil
		case "float64":
			return "f", "Float64", nil
		}
	case *ast.ArrayType:
		if id, ok := t.Elt.(*ast.Ident); ok && t.Len == nil && id.Name == "string" {
			return "S", "Strings", nil
		}
	}
	return "", "", fmt.Errorf("field type %s is not one of string, bool, int32, float64, []string", fieldTypeText(e))
}

func fieldTypeText(e ast.Expr) string {
	var b bytes.Buffer
	_ = format.Node(&b, token.NewFileSet(), e)
	return b.String()
}

func lowerFirst(s string) string {
	r := []rune(s)
	r[0] = unicode.ToLower(r[0])
	return string(r)
}

// islandCmd runs `fletch island gen` and `fletch island build`.
func islandCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	const use = "usage: fletch island gen <package dir> <import path> <out file> <Type>...\n       fletch island build [--dev] [--gc mode] [--cache volume] [-o dir] <name>"
	if len(args) == 0 {
		fmt.Fprintln(stderr, use)
		return 2
	}
	switch args[0] {
	case "gen":
		if len(args) < 5 {
			fmt.Fprintln(stderr, use)
			return 2
		}
		out, err := filepath.Abs(args[3])
		if err != nil {
			fmt.Fprintln(stderr, "fletch island:", err)
			return 1
		}
		pkgName, err := packageNameOf(filepath.Dir(out))
		if err != nil {
			fmt.Fprintln(stderr, "fletch island:", err)
			return 1
		}
		src, err := genCodec(args[1], args[2], pkgName, args[4:])
		if err != nil {
			fmt.Fprintln(stderr, "fletch island:", err)
			return 1
		}
		if err := os.WriteFile(out, src, 0o644); err != nil {
			fmt.Fprintln(stderr, "fletch island:", err)
			return 1
		}
		return 0
	case "build":
		fl := newFlags("island build", stderr)
		dev := fl.Bool("dev", false, "build with -opt=1 for fast rebuilds")
		gc := fl.String("gc", "", "TinyGo -gc mode")
		cache := fl.String("cache", "", "Docker volume for TinyGo and Go caches")
		outDir := fl.String("o", filepath.Join(".fletch", "islands"), "output directory")
		if err := fl.Parse(args[1:]); err != nil || fl.NArg() != 1 {
			fmt.Fprintln(stderr, use)
			return 2
		}
		name := fl.Arg(0)
		diags, err := checkIslands(ctx, ".")
		if err != nil {
			fmt.Fprintln(stderr, "fletch island:", err)
			return 1
		}
		for _, d := range diags {
			fmt.Fprintf(stdout, "%s:%d:%d: %s %s: %s\n", d.File, d.Line, d.Col, d.Severity, d.Code, d.Message)
		}
		if len(diags) > 0 {
			return 1
		}
		res, err := buildIsland(ctx, islandBuild{Root: ".", Name: name, Out: filepath.Join(*outDir, name+".wasm"), Prod: !*dev, GC: *gc, Cache: *cache}, stderr)
		if err != nil {
			fmt.Fprintln(stderr, "fletch island:", err)
			return 1
		}
		fmt.Fprintf(stdout, "%s: %d bytes, %d brotli, %s (%s)\n", res.Out, res.Raw, res.Brotli, res.Duration.Round(time.Millisecond), res.Runner)
		code := 0
		for _, d := range res.Diags {
			fmt.Fprintf(stdout, "%s: %s %s: %s\n", d.File, d.Severity, d.Code, d.Message)
			if d.Severity == ax.SeverityError {
				code = 1
			}
		}
		return code
	}
	fmt.Fprintln(stderr, use)
	return 2
}

// packageNameOf is the package clause of the Go files in dir.
func packageNameOf(dir string) (string, error) {
	pkgs, err := parseGoDir(token.NewFileSet(), dir, nil, parser.PackageClauseOnly)
	if err != nil {
		return "", err
	}
	for name := range pkgs {
		if !strings.HasSuffix(name, "_test") {
			return name, nil
		}
	}
	return "", fmt.Errorf("no Go package in %s", dir)
}

// parseGoDir parses the .go files in dir that include accepts (all when nil),
// grouped by package name. Like the go/parser.ParseDir it replaces, it ignores
// build constraints.
func parseGoDir(fset *token.FileSet, dir string, include func(name string) bool, mode parser.Mode) (map[string][]*ast.File, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	pkgs := map[string][]*ast.File{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || (include != nil && !include(name)) {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, mode)
		if err != nil {
			return nil, err
		}
		pkgs[f.Name.Name] = append(pkgs[f.Name.Name], f)
	}
	return pkgs, nil
}
