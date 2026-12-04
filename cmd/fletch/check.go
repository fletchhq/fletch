package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/crest/tools/compilerhost"
	"github.com/fletchhq/fletch/elements/icon"
	"github.com/fletchhq/fletch/router"
)

type checkOptions struct {
	coldPlugins bool
	// noGo skips go vet and the type-check of generated template code.
	noGo bool
}

func checkCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fl := newFlags("check", stderr)
	asJSON := fl.Bool("json", false, "print diagnostics as JSON")
	cold := fl.Bool("cold-plugins", false, "verify Crest plugins are deterministic against an empty cache (W0343)")
	goChecks := fl.Bool("go", true, "run go vet and type-check generated template code")
	if err := fl.Parse(args); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	fail := func(err error) int {
		if *asJSON {
			writeJSONError(stdout, "check_failed", err)
		} else {
			fmt.Fprintln(stderr, "fletch check:", err)
		}
		return 1
	}
	if _, err := os.Stat("go.mod"); err != nil {
		return fail(&ax.ToolError{Code: "no_app", Message: "no go.mod here, so this is not a Fletch app", Hint: "run fletch check in the app root, or create an app with fletch new <name>"})
	}
	diags, err := runCheck(ctx, stderr, checkOptions{coldPlugins: *cold, noGo: !*goChecks})
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		writeValue(stdout, stderr, diags)
	} else if len(diags) == 0 {
		fmt.Fprintln(stdout, "ok: 0 diagnostics")
	} else {
		st := cli.StyleFor(stdout)
		for _, d := range diags {
			sev := string(d.Severity)
			switch d.Severity {
			case ax.SeverityError:
				sev = st.Red(sev)
			case ax.SeverityWarning:
				sev = st.Yellow(sev)
			}
			fmt.Fprintf(stdout, "%s %s %s: %s\n", st.Bold(fmt.Sprintf("%s:%d:%d:", d.File, d.Line, d.Col)), sev, st.Dim(d.Code), d.Message)
			if d.Hint != "" {
				fmt.Fprintf(stdout, "\t%s %s\n", st.Cyan("hint:"), d.Hint)
			}
		}
	}
	if slices.ContainsFunc(diags, func(d ax.Diagnostic) bool { return d.Severity == ax.SeverityError }) {
		return 1
	}
	return 0
}

// runCheck runs every check on the app in the working directory and
// returns its diagnostics sorted by position.
func runCheck(ctx context.Context, stderr io.Writer, opts checkOptions) ([]ax.Diagnostic, error) {
	tree, err := scanTree(".")
	if err != nil {
		return nil, err
	}
	diags := []ax.Diagnostic{}
	diags = append(diags, checkRoutes(tree)...)
	diags = append(diags, checkAuth(tree)...)
	diags = append(diags, checkAssets(tree)...)
	diags = append(diags, checkCardFields(tree)...)
	diags = append(diags, checkModules(".")...)
	diags = append(diags, checkSchemaDrift(".")...)
	diags = append(diags, checkOpenAPI(".")...)
	diags = append(diags, checkConfig(".")...)
	islands, err := checkIslands(ctx, ".")
	if err != nil {
		return nil, err
	}
	diags = append(diags, islands...)
	tmpl, err := checkTemplates(ctx, stderr, tree, opts)
	if err != nil {
		return nil, err
	}
	diags = append(diags, tmpl...)
	if !opts.noGo {
		gd, err := goVet(ctx, tree)
		if err != nil {
			return nil, err
		}
		diags = append(diags, gd...)
	}
	for i := range diags {
		diags[i].File = filepath.ToSlash(diags[i].File)
	}
	slices.SortStableFunc(diags, func(a, b ax.Diagnostic) int {
		if c := strings.Compare(a.File, b.File); c != 0 {
			return c
		}
		if a.Line != b.Line {
			return a.Line - b.Line
		}
		if a.Col != b.Col {
			return a.Col - b.Col
		}
		return strings.Compare(a.Code, b.Code)
	})
	return diags, nil
}

// sourceTree is the app's parsed Go files and its template files.
type sourceTree struct {
	fset  *token.FileSet
	files []*goast.File
	// paths are the files' paths relative to the root, by index.
	paths []string
	crest []string
}

func (t *sourceTree) pos(p token.Pos) (string, int, int) {
	pp := t.fset.Position(p)
	return pp.Filename, pp.Line, pp.Column
}

func scanTree(root string) (*sourceTree, error) {
	t := &sourceTree{fset: token.NewFileSet()}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDir(root, p, d) || p == "data" {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(p, ".crest"):
			t.crest = append(t.crest, p)
		case strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") && p != pluginsFile:
			f, err := parser.ParseFile(t.fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				// go vet reports syntax errors in the GO diagnostics.
				return nil
			}
			t.files = append(t.files, f)
			t.paths = append(t.paths, p)
		}
		return nil
	})
	return t, err
}

func diag(code string, sev ax.Severity, file string, line, col int, msg, hint string) ax.Diagnostic {
	return ax.Diagnostic{Code: code, Severity: sev, File: file, Line: line, Col: col, Message: msg, Hint: hint}
}

// typedRoutes maps router helper names to their HTTP methods.
var typedRoutes = map[string]string{
	"GetJSON": http.MethodGet, "PostJSON": http.MethodPost, "PutJSON": http.MethodPut,
	"PatchJSON": http.MethodPatch, "DeleteJSON": http.MethodDelete,
	"GetText": http.MethodGet, "PostText": http.MethodPost, "GetHTML": http.MethodGet,
	"GetPage": http.MethodGet, "PostForm": http.MethodPost, "PutForm": http.MethodPut,
	"PatchForm": http.MethodPatch, "DeleteForm": http.MethodDelete,
}

type foundRoute struct {
	method, pattern, name string
	opaque                bool
	file                  string
	line, col             int
}

// findRoutes reads route registrations whose pattern is a string literal:
// r.Handle(method, pattern, h, router.WithName(n)), router.GetJSON(r, n,
// pattern, h) and the other typed helpers, fletch.MountLive(r, n, pattern,
// ...), with prefixes from g := r.Group(prefix) in the same function.
func findRoutes(t *sourceTree) []foundRoute {
	var out []foundRoute
	for _, f := range t.files {
		for _, decl := range f.Decls {
			fn, ok := decl.(*goast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			prefix := map[string]string{}
			opaque := map[string]bool{}
			goast.Inspect(fn.Body, func(n goast.Node) bool {
				switch n := n.(type) {
				case *goast.AssignStmt:
					if len(n.Lhs) == 1 && len(n.Rhs) == 1 {
						if call, ok := n.Rhs[0].(*goast.CallExpr); ok {
							if recv, name := selector(call.Fun); name == "Group" && len(call.Args) > 0 {
								if id, ok := n.Lhs[0].(*goast.Ident); ok {
									if lit, ok := stringLit(call.Args[0]); ok {
										prefix[id.Name] = prefix[recv] + lit
										opaque[id.Name] = opaque[recv]
									} else {
										opaque[id.Name] = true
									}
								}
							}
						}
					}
				case *goast.CallExpr:
					if r, ok := routeCall(n, prefix, opaque); ok {
						r.file, r.line, r.col = t.pos(n.Pos())
						out = append(out, r)
					}
				}
				return true
			})
		}
	}
	return out
}

func routeCall(call *goast.CallExpr, prefix map[string]string, opaque map[string]bool) (foundRoute, bool) {
	fun := call.Fun
	if ix, ok := fun.(*goast.IndexListExpr); ok {
		fun = ix.X
	} else if ix, ok := fun.(*goast.IndexExpr); ok {
		fun = ix.X
	}
	recv, name := selector(fun)
	argIdent := func(i int) string {
		if id, ok := call.Args[i].(*goast.Ident); ok {
			return id.Name
		}
		return ""
	}
	switch {
	case name == "Handle" && len(call.Args) >= 3:
		method, ok := httpMethod(call.Args[0])
		pattern, ok2 := stringLit(call.Args[1])
		if !ok || !ok2 {
			return foundRoute{}, false
		}
		r := foundRoute{method: method, pattern: prefix[recv] + pattern, opaque: opaque[recv]}
		for _, opt := range call.Args[3:] {
			if c, ok := opt.(*goast.CallExpr); ok {
				if _, n := selector(c.Fun); n == "WithName" && len(c.Args) == 1 {
					r.name, _ = stringLit(c.Args[0])
				}
			}
		}
		return r, true
	case typedRoutes[name] != "" && len(call.Args) == 4, name == "MountLive" && len(call.Args) >= 4:
		routeName, ok := stringLit(call.Args[1])
		pattern, ok2 := stringLit(call.Args[2])
		if !ok || !ok2 {
			return foundRoute{}, false
		}
		method := typedRoutes[name]
		if name == "MountLive" {
			method = http.MethodGet
		}
		return foundRoute{method: method, name: routeName, pattern: prefix[argIdent(0)] + pattern, opaque: opaque[argIdent(0)]}, true
	}
	return foundRoute{}, false
}

func selector(e goast.Expr) (recv, name string) {
	sel, ok := e.(*goast.SelectorExpr)
	if !ok {
		return "", ""
	}
	if id, ok := sel.X.(*goast.Ident); ok {
		recv = id.Name
	}
	return recv, sel.Sel.Name
}

func stringLit(e goast.Expr) (string, bool) {
	lit, ok := e.(*goast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(lit.Value)
	return s, err == nil
}

func httpMethod(e goast.Expr) (string, bool) {
	if s, ok := stringLit(e); ok {
		return s, s != ""
	}
	if _, name := selector(e); strings.HasPrefix(name, "Method") {
		return strings.ToUpper(strings.TrimPrefix(name, "Method")), true
	}
	return "", false
}

// checkRoutes reports W0101 duplicate names, W0102 duplicate method and
// pattern, W0103 invalid patterns, and W0104 patterns the router cannot
// hold together, using the router's own validation.
func checkRoutes(t *sourceTree) []ax.Diagnostic {
	var diags []ax.Diagnostic
	names := map[string]foundRoute{}
	paths := map[string]foundRoute{}
	rt := router.New()
	for _, r := range findRoutes(t) {
		check := r.pattern
		if r.opaque {
			check = "/_" + check
		}
		if err := registerRoute(router.New(), r.method, check, ""); err != nil {
			diags = append(diags, diag("W0103", ax.SeverityError, r.file, r.line, r.col, err.Error(),
				"a pattern starts with / and each {param} starts a segment; only a trailing {name...} spans segments"))
			continue
		}
		if r.opaque {
			continue
		}
		key := r.method + " " + r.pattern
		if first, dup := paths[key]; dup {
			diags = append(diags, diag("W0102", ax.SeverityError, r.file, r.line, r.col,
				fmt.Sprintf("route %s is already registered at %s:%d", key, filepath.ToSlash(first.file), first.line),
				"remove one registration or change its method or path"))
			continue
		}
		paths[key] = r
		if r.name != "" {
			if first, dup := names[r.name]; dup {
				diags = append(diags, diag("W0101", ax.SeverityError, r.file, r.line, r.col,
					fmt.Sprintf("route name %q is already used by %s %s at %s:%d", r.name, first.method, first.pattern, filepath.ToSlash(first.file), first.line),
					"route names are unique; rename one"))
				continue
			}
			names[r.name] = r
		}
		if err := registerRoute(rt, r.method, r.pattern, ""); err != nil {
			diags = append(diags, diag("W0104", ax.SeverityError, r.file, r.line, r.col, err.Error(),
				"two patterns overlap in a way the router cannot match; rename a parameter or a segment"))
		}
	}
	return diags
}

// registerRoute adds a route to rt and turns the router's panic into an
// error, so the check uses exactly the router's rules.
func registerRoute(rt *router.Router, method, pattern, name string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	var opts []router.RouteOption
	if name != "" {
		opts = append(opts, router.WithName(name))
	}
	rt.Handle(method, pattern, http.NotFoundHandler(), opts...)
	return nil
}

var bindTagRE = regexp.MustCompile(`\b(path|query|form|validate):"`)

type inputType struct {
	file      string
	line, col int
	binds     bool
	public    bool
}

type authMethod struct {
	file         string
	line, col    int
	returnsNil   bool
	isAuthorize  bool
	isBind       bool
	receiverType string
}

// checkAuth reports W0201 for an input struct (binding tags or a Bind
// method) with no Authorize that does not embed Public, and W0207 for an
// Authorize that only returns nil.
func checkAuth(t *sourceTree) []ax.Diagnostic {
	types := map[string]*inputType{}
	var methods []authMethod
	for i, f := range t.files {
		dir := filepath.Dir(t.paths[i])
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *goast.GenDecl:
				for _, spec := range d.Specs {
					ts, ok := spec.(*goast.TypeSpec)
					if !ok {
						continue
					}
					st, ok := ts.Type.(*goast.StructType)
					if !ok {
						continue
					}
					it := &inputType{}
					it.file, it.line, it.col = t.pos(ts.Name.Pos())
					for _, field := range st.Fields.List {
						if field.Tag != nil && bindTagRE.MatchString(field.Tag.Value) {
							it.binds = true
						}
						if len(field.Names) == 0 && embedsPublic(field.Type) {
							it.public = true
						}
					}
					types[dir+"."+ts.Name.Name] = it
				}
			case *goast.FuncDecl:
				if d.Recv == nil || len(d.Recv.List) != 1 || (d.Name.Name != "Authorize" && d.Name.Name != "Bind") {
					continue
				}
				m := authMethod{isAuthorize: d.Name.Name == "Authorize", isBind: d.Name.Name == "Bind", receiverType: dir + "." + recvTypeName(d.Recv.List[0].Type)}
				m.file, m.line, m.col = t.pos(d.Name.Pos())
				m.returnsNil = d.Body != nil && len(d.Body.List) == 1 && isReturnNil(d.Body.List[0])
				methods = append(methods, m)
			}
		}
	}
	hasAuthorize := map[string]bool{}
	for _, m := range methods {
		if m.isAuthorize {
			hasAuthorize[m.receiverType] = true
		}
		if m.isBind {
			if it := types[m.receiverType]; it != nil {
				it.binds = true
			}
		}
	}
	var diags []ax.Diagnostic
	for key, it := range types {
		if !it.binds || it.public || hasAuthorize[key] {
			continue
		}
		name := key[strings.LastIndex(key, ".")+1:]
		diags = append(diags, diag("W0201", ax.SeverityError, it.file, it.line, it.col,
			fmt.Sprintf("input %s binds request fields but has no Authorize method and does not embed fletch.Public", name),
			fmt.Sprintf("add func (in *%s) Authorize(ctx context.Context) error, or embed fletch.Public if anyone may call it", name)))
	}
	for _, m := range methods {
		if m.isAuthorize && m.returnsNil {
			if it := types[m.receiverType]; it != nil && it.binds {
				diags = append(diags, diag("W0207", ax.SeverityWarning, m.file, m.line, m.col,
					"Authorize only returns nil, so every caller is allowed",
					"embed fletch.Public to say that on purpose, or check the caller here"))
			}
		}
	}
	return diags
}

func embedsPublic(e goast.Expr) bool {
	if id, ok := e.(*goast.Ident); ok {
		return id.Name == "Public"
	}
	_, name := selector(e)
	return name == "Public"
}

func recvTypeName(e goast.Expr) string {
	switch x := e.(type) {
	case *goast.StarExpr:
		return recvTypeName(x.X)
	case *goast.Ident:
		return x.Name
	case *goast.IndexExpr:
		return recvTypeName(x.X)
	case *goast.IndexListExpr:
		return recvTypeName(x.X)
	}
	return ""
}

func isReturnNil(s goast.Stmt) bool {
	ret, ok := s.(*goast.ReturnStmt)
	if !ok || len(ret.Results) != 1 {
		return false
	}
	id, ok := ret.Results[0].(*goast.Ident)
	return ok && id.Name == "nil"
}

var assetCallRE = regexp.MustCompile(`\basset\(\s*"([^"]*)"\s*\)`)

// checkAssets reports W0401 for asset("...") in a template that names no
// file under assets/: the file itself, a TypeScript or JSX entry for a .js
// name, or a plugin artifact under assets/gen.
func checkAssets(t *sourceTree) []ax.Diagnostic {
	var diags []ax.Diagnostic
	for _, path := range t.crest {
		src, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		for _, m := range assetCallRE.FindAllSubmatchIndex(src, -1) {
			name := string(src[m[2]:m[3]])
			if assetExists(name) {
				continue
			}
			line, col := lineCol(src, m[0])
			diags = append(diags, diag("W0401", ax.SeverityError, path, line, col,
				fmt.Sprintf("asset(%q) names no file under resources/ or assets/", name),
				"add resources/"+name+", or fix the name; names are relative to resources/ (assets/ in older apps)"))
		}
	}
	return diags
}

func assetExists(name string) bool {
	if strings.HasPrefix(name, "data:") || strings.Contains(name, "://") {
		return true
	}
	clean := filepath.ToSlash(filepath.Clean(name))
	if !fs.ValidPath(clean) {
		return false
	}
	candidates := []string{clean}
	if strings.HasSuffix(clean, ".js") {
		base := strings.TrimSuffix(clean, ".js")
		for _, ext := range []string{".ts", ".tsx", ".jsx", ".mjs"} {
			candidates = append(candidates, base+ext)
		}
	}
	for _, root := range []string{"resources", "assets"} {
		for _, c := range candidates {
			if st, err := os.Stat(filepath.Join(root, filepath.FromSlash(c))); err == nil && !st.IsDir() {
				return true
			}
		}
	}
	return false
}

func lineCol(src []byte, off int) (int, int) {
	line := 1 + bytes.Count(src[:off], []byte("\n"))
	col := off - bytes.LastIndexByte(src[:off], '\n')
	return line, col
}

// checkTemplates runs the Crest compiler's check over the directories that
// hold templates, with the same plugins `fletch gen` uses. Go errors in
// generated code come back at their .crest positions.
func checkTemplates(ctx context.Context, stderr io.Writer, t *sourceTree, opts checkOptions) ([]ax.Diagnostic, error) {
	var dirs []string
	for _, p := range t.crest {
		if d := filepath.Dir(p); !slices.Contains(dirs, d) {
			dirs = append(dirs, d)
		}
	}
	if len(dirs) == 0 {
		return nil, nil
	}
	args := []string{"check", "--json"}
	if opts.coldPlugins {
		args = append(args, "--cold-plugins")
	}
	if opts.noGo {
		args = append(args, "--go=false")
	}
	args = append(args, dirs...)
	var out, errOut bytes.Buffer
	code, err := runCompiler(ctx, args, &out, &errOut, stderr)
	if err != nil {
		return nil, err
	}
	var diags []ax.Diagnostic
	if jerr := json.Unmarshal(out.Bytes(), &diags); jerr != nil {
		return nil, fmt.Errorf("crest check (exit %d): %s", code, strings.TrimSpace(errOut.String()))
	}
	for i := range diags {
		if f := diags[i].Fix; f != nil && f.Kind == ax.FixCommand && diags[i].Hint == "" {
			diags[i].Hint = "run " + strings.Replace(f.Command, "crest gen", "fletch gen", 1)
		}
	}
	return diags, nil
}

// pluginAssetsDir is where plugin artifacts go and where --cold-plugins
// finds the committed ones; the app serves it at /assets/gen.
const pluginAssetsDir = "assets/gen"

// runCompiler runs the template compiler with args: the app's own compiler
// when it has fletch.plugins.go, else the built-in one in process. Compile
// and check write plugin artifacts to pluginAssetsDir.
func runCompiler(ctx context.Context, args []string, stdout, stderr, log io.Writer) (int, error) {
	if len(args) > 0 && slices.Contains([]string{"compile", "gen", "check"}, args[0]) {
		args = append([]string{args[0], "--assets", filepath.FromSlash(pluginAssetsDir), "--asset-prefix", "/" + pluginAssetsDir}, args[1:]...)
	}
	if _, err := os.Stat(pluginsFile); errors.Is(err, fs.ErrNotExist) {
		return compilerhost.Run(ctx, args, stdout, stderr, compilerhost.Elements(icon.Element())), nil
	}
	bin, err := ensureCompiler(ctx, log)
	if err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), nil
		}
		return 0, err
	}
	return 0, nil
}

var goErrRE = regexp.MustCompile(`^(?:vet: )?(\S+?\.go):(\d+):(\d+): (.+)$`)

// goVet runs go vet on the module and reports its findings with code GO,
// leaving out generated template code, which checkTemplates already maps
// to .crest positions.
func goVet(ctx context.Context, t *sourceTree) ([]ax.Diagnostic, error) {
	if _, err := os.Stat("go.mod"); err != nil || len(t.files) == 0 {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, "go", "vet", "./...")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil, nil
	}
	var diags []ax.Diagnostic
	inTemplates := false
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		m := goErrRE.FindStringSubmatch(strings.TrimSpace(sc.Text()))
		if m == nil {
			continue
		}
		if strings.HasSuffix(m[1], "_crest.go") {
			inTemplates = true
			continue
		}
		line, _ := strconv.Atoi(m[2])
		col, _ := strconv.Atoi(m[3])
		file := strings.TrimPrefix(filepath.ToSlash(m[1]), "./")
		diags = append(diags, diag("GO", ax.SeverityError, file, line, col, m[4], ""))
	}
	var exit *exec.ExitError
	if len(diags) == 0 && !errors.As(err, &exit) {
		return nil, fmt.Errorf("go vet: %v\n%s", err, out)
	}
	hint := diagnoseGoBuildError(".", string(out))
	if hint != nil {
		return []ax.Diagnostic{diag("GO001", ax.SeverityError, "", 0, 0, "go vet failed: "+strings.TrimSpace(string(out)), hint.Text)}, nil
	}
	if len(diags) == 0 && !inTemplates {
		fix := "fix the package layout or build error above; go vet ./... must pass"
		if hint != nil {
			fix = hint.Text
		}
		diags = append(diags, diag("GO001", ax.SeverityError, "", 0, 0, "go vet failed: "+strings.TrimSpace(string(out)), fix))
	} else if hint != nil && len(diags) > 0 && diags[0].Hint == "" {
		diags[0].Hint = hint.Text
	}
	return diags, nil
}
