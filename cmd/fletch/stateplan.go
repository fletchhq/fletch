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
	"go/parser"
	"go/printer"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/fletchhq/fletch/ax"
)

const stateUsage = `usage:
  fletch state plan [dir] [--baseline <file>] [--json] [--fail-on-remount] [--all]
  fletch state plan [dir] --write-manifest[=<file>]`

var crestFingerprint = regexp.MustCompile(`Fingerprint:\s*"([^"]*)"`)

// writeManifestFlag is a bool flag that also takes `=<file>`.
type writeManifestFlag struct {
	on   bool
	path string
}

func (f *writeManifestFlag) IsBoolFlag() bool { return true }
func (f *writeManifestFlag) String() string   { return f.path }
func (f *writeManifestFlag) Set(v string) error {
	switch v {
	case "true":
		f.on = true
	case "false":
		f.on = false
	default:
		f.on, f.path = true, v
	}
	return nil
}

func stateCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || args[0] != "plan" {
		fmt.Fprintln(stderr, stateUsage)
		return 2
	}
	fl := newFlags("state plan", stderr)
	baseline := fl.String("baseline", "", "baseline manifest (default <dir>/"+ax.StateManifestFile+")")
	manifest := fl.String("manifest", "", "manifest path for --write-manifest")
	asJSON := fl.Bool("json", false, "print JSON")
	failOnRemount := fl.Bool("fail-on-remount", false, "exit 1 when any component would remount")
	all := fl.Bool("all", false, "include static Crest views, not only Live components")
	var write writeManifestFlag
	fl.Var(&write, "write-manifest", "write the current manifest and exit")
	fl.Var(&write, "write", "alias of --write-manifest")
	if err := fl.Parse(interspersed(args[1:], "json", "fail-on-remount", "all", "write-manifest", "write")); err != nil || fl.NArg() > 1 {
		fmt.Fprintln(stderr, stateUsage)
		return 2
	}
	root := "."
	if fl.NArg() == 1 {
		root = fl.Arg(0)
	}
	cur, err := scanStateManifest(root)
	if err != nil {
		fmt.Fprintln(stderr, "fletch state plan:", err)
		return 1
	}
	defaultPath := filepath.Join(root, filepath.FromSlash(ax.StateManifestFile))
	if write.on {
		target := firstNonEmpty(write.path, *manifest, defaultPath)
		b, err := json.MarshalIndent(cur, "", "  ")
		if err == nil {
			err = os.MkdirAll(filepath.Dir(target), 0o755)
		}
		if err == nil {
			err = os.WriteFile(target, append(b, '\n'), 0o644)
		}
		if err != nil {
			fmt.Fprintln(stderr, "fletch state plan:", err)
			return 1
		}
		if *asJSON {
			return writeValue(stdout, stderr, map[string]any{"wrote": filepath.ToSlash(target), "manifest": cur})
		}
		fmt.Fprintf(stdout, "wrote %s (%d components)\n", filepath.ToSlash(target), len(cur.Components))
		return 0
	}
	basePath, explicit := firstNonEmpty(*baseline, *manifest), true
	if basePath == "" {
		basePath, explicit = defaultPath, false
	}
	plan, err := planAgainst(cur, basePath, explicit)
	if err != nil {
		fmt.Fprintln(stderr, "fletch state plan:", err)
		return 1
	}
	if !*all {
		plan = plan.LiveOnly()
	}
	if *asJSON {
		if code := writeValue(stdout, stderr, plan); code != 0 {
			return code
		}
	} else {
		printStatePlan(stdout, plan)
	}
	if *failOnRemount && plan.Remount > 0 {
		fmt.Fprintf(stderr, "fletch state plan: %d component(s) would remount\n", plan.Remount)
		return 1
	}
	return 0
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// planAgainst diffs cur with the manifest at basePath. A missing default
// baseline gives an all-remount plan; a missing explicit one is an error.
func planAgainst(cur ax.StateManifest, basePath string, explicit bool) (ax.StatePlan, error) {
	b, err := os.ReadFile(basePath)
	switch {
	case errors.Is(err, fs.ErrNotExist) && !explicit:
		return ax.DiffState(nil, cur), nil
	case err != nil:
		return ax.StatePlan{}, err
	}
	base, err := ax.ParseStateManifest(b)
	if err != nil {
		return ax.StatePlan{}, fmt.Errorf("%s: %w", basePath, err)
	}
	return ax.DiffState(&base, cur), nil
}

func printStatePlan(w io.Writer, plan ax.StatePlan) {
	fmt.Fprintf(w, "state plan: %d components: %d resume, %d rerender, %d remount\n",
		len(plan.Components), plan.Resume, plan.Rerender, plan.Remount)
	if plan.Note != "" {
		fmt.Fprintln(w, "note:", plan.Note)
	}
	for _, e := range plan.Components {
		kind := ""
		if e.Kind == ax.KindStatic {
			kind = " (static)"
		}
		fmt.Fprintf(w, "  %-9s %s.%s%s  %s\n", e.Class, path.Base(e.Package), e.Type, kind, e.Reason)
	}
}

// scanStateManifest fingerprints every Live component under root.
func scanStateManifest(root string) (ax.StateManifest, error) {
	m := ax.StateManifest{Version: ax.StateManifestVersion, Components: []ax.StateComponent{}}
	st, err := os.Stat(root)
	if err != nil {
		return m, err
	}
	if !st.IsDir() {
		return m, fmt.Errorf("%s is not a directory", root)
	}
	module := moduleAt(root)
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		name := d.Name()
		if p != root && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") || name == "vendor" || name == "testdata" || name == "node_modules") {
			return filepath.SkipDir
		}
		if p != root {
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}
		rel, _ := filepath.Rel(root, p)
		comps, err := scanStateDir(p, filepath.ToSlash(rel), module)
		m.Components = append(m.Components, comps...)
		return err
	})
	return m.Sorted(), err
}

func moduleAt(root string) string {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			mod, _, _ := strings.Cut(strings.TrimSpace(rest), "//")
			return strings.Trim(strings.TrimSpace(mod), `"`)
		}
	}
	return ""
}

type stateType struct {
	file    string
	spec    *ast.TypeSpec
	methods map[string]*ast.FuncDecl
}

func scanStateDir(dir, rel, module string) ([]ax.StateComponent, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	types := map[string]*stateType{}
	var order []string
	var methods []*ast.FuncDecl
	files := map[*ast.FuncDecl]*ast.File{}
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, 0)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.ToSlash(filepath.Join(rel, n)), err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, s := range d.Specs {
					if ts, ok := s.(*ast.TypeSpec); ok {
						types[ts.Name.Name] = &stateType{file: n, spec: ts, methods: map[string]*ast.FuncDecl{}}
						order = append(order, ts.Name.Name)
					}
				}
			case *ast.FuncDecl:
				if d.Recv != nil && len(d.Recv.List) == 1 {
					methods = append(methods, d)
					files[d] = f
				}
			}
		}
	}
	for _, fn := range methods {
		if t := types[recvName(fn.Recv.List[0].Type)]; t != nil {
			t.methods[fn.Name.Name] = fn
		}
	}
	pkgPath := path.Join(module, rel)
	var out []ax.StateComponent
	for _, name := range order {
		t := types[name]
		kind := componentKind(t, files)
		if kind == "" {
			continue
		}
		stateHash, err := hashStateShape(t.spec)
		if err != nil {
			return nil, err
		}
		out = append(out, ax.StateComponent{
			Package:      strings.TrimPrefix(pkgPath, "/"),
			Type:         name,
			File:         path.Join(rel, t.file),
			Kind:         kind,
			StateHash:    stateHash,
			TemplateHash: hashTemplate(dir, t.file, name),
		})
	}
	return out, nil
}

func recvName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

// componentKind is KindLive for a type with Mount(*live.Ctx) error,
// KindStatic for one that only has RenderSlots, and "" for any other.
func componentKind(t *stateType, files map[*ast.FuncDecl]*ast.File) ax.StateKind {
	if hasMount(t, files) {
		return ax.KindLive
	}
	if _, ok := t.methods["RenderSlots"]; ok {
		return ax.KindStatic
	}
	return ""
}

const livePkgPath = "github.com/fletchhq/fletch/live"

func hasMount(t *stateType, files map[*ast.FuncDecl]*ast.File) bool {
	m, ok := t.methods["Mount"]
	if !ok {
		return false
	}
	ft := m.Type
	if ft.Params == nil || len(ft.Params.List) != 1 || ft.Results == nil || len(ft.Results.List) != 1 {
		return false
	}
	star, ok := ft.Params.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	res, ok := ft.Results.List[0].Type.(*ast.Ident)
	if !ok || res.Name != "error" {
		return false
	}
	switch x := star.X.(type) {
	case *ast.SelectorExpr:
		q, ok := x.X.(*ast.Ident)
		return ok && x.Sel.Name == "Ctx" && importsLiveAs(files[m], q.Name)
	case *ast.Ident:
		return x.Name == "Ctx" && importsLiveAs(files[m], ".")
	}
	return false
}

// importsLiveAs reports whether f imports the live package under the
// local name name, "." for a dot import.
func importsLiveAs(f *ast.File, name string) bool {
	if f == nil {
		return false
	}
	for _, imp := range f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != livePkgPath {
			continue
		}
		local := path.Base(p)
		if imp.Name != nil {
			local = imp.Name.Name
		}
		if local == name {
			return true
		}
	}
	return false
}

func exprString(e ast.Expr) (string, error) {
	var b bytes.Buffer
	if err := printer.Fprint(&b, token.NewFileSet(), e); err != nil {
		return "", err
	}
	return strings.Join(strings.Fields(b.String()), " "), nil
}

// hashStateShape hashes a type's field names, types, tags, and embedded
// types. Comments, formatting, and method bodies do not reach the hash.
func hashStateShape(ts *ast.TypeSpec) (string, error) {
	var b strings.Builder
	if ts.TypeParams != nil {
		for _, f := range ts.TypeParams.List {
			typ, err := exprString(f.Type)
			if err != nil {
				return "", err
			}
			for _, n := range f.Names {
				fmt.Fprintf(&b, "tparam %s %s\n", n.Name, typ)
			}
		}
	}
	st, ok := ts.Type.(*ast.StructType)
	if !ok {
		typ, err := exprString(ts.Type)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "type %s\n", typ)
		return sum(b.String()), nil
	}
	for _, f := range st.Fields.List {
		typ, err := exprString(f.Type)
		if err != nil {
			return "", err
		}
		tag := ""
		if f.Tag != nil {
			tag = f.Tag.Value
		}
		if len(f.Names) == 0 {
			fmt.Fprintf(&b, "embed %s %s\n", typ, tag)
			continue
		}
		for _, n := range f.Names {
			fmt.Fprintf(&b, "field %s %s %s\n", n.Name, typ, tag)
		}
	}
	return sum(b.String()), nil
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// hashTemplate hashes the component's paired template: the fingerprints in
// its generated _crest.go when present, else the normalized .crest source.
// A component with no template hashes the empty string.
func hashTemplate(dir, goFile, typ string) string {
	stem := strings.TrimSuffix(goFile, ".go")
	for _, stem := range []string{stem, snake(typ)} {
		if b, err := os.ReadFile(filepath.Join(dir, stem+"_crest.go")); err == nil {
			var fps []string
			for _, m := range crestFingerprint.FindAllStringSubmatch(string(b), -1) {
				fps = append(fps, m[1])
			}
			if len(fps) > 0 {
				return sum("fingerprints\n" + strings.Join(fps, "\n"))
			}
		}
		if b, err := os.ReadFile(filepath.Join(dir, stem+".crest")); err == nil {
			src := strings.ReplaceAll(string(b), "\r\n", "\n")
			lines := strings.Split(src, "\n")
			for i := range lines {
				lines[i] = strings.TrimRight(lines[i], " \t")
			}
			return sum("source\n" + strings.TrimSpace(strings.Join(lines, "\n")))
		}
	}
	return sum("")
}

func snake(s string) string {
	var out []rune
	rs := []rune(s)
	for i, r := range rs {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(rs[i-1]) || (i+1 < len(rs) && unicode.IsLower(rs[i+1]))) {
				out = append(out, '_')
			}
			r = unicode.ToLower(r)
		}
		out = append(out, r)
	}
	return string(out)
}
