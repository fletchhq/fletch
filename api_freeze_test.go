package fletch_test

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// frozenPackages are the v1.0 contracts of docs/stability.md. crest/ast is
// frozen with crest/plugin because ElementPlugin.Build receives its nodes.
// ai and ai/mcp, the core AI contracts, joined after the agent runtime was
// built on them.
var frozenPackages = []string{
	"crest/plugin",
	"crest/ast",
	"assets",
	"assets/pipeline",
	"images",
	"storage",
	"cache",
	"quiver",
	"auth",
	"pubsub",
	"mail",
	"data",
	"ai",
	"ai/mcp",
}

const apiFreezeFile = "testdata/api_freeze.txt"

var updateAPI = flag.Bool("update", false, "rewrite "+apiFreezeFile+" from the current source")

// TestAPIFreeze compares the exported API of every frozen package with the
// committed snapshot. Removing or changing anything, or adding a method to
// an existing interface, is a v2 change; additions are recorded with
// -update.
func TestAPIFreeze(t *testing.T) {
	var got []string
	for _, dir := range frozenPackages {
		lines := packageAPI(t, dir)
		if len(lines) == 0 {
			t.Fatalf("%s exports nothing", dir)
		}
		got = append(got, lines...)
	}
	if *updateAPI {
		if err := os.WriteFile(apiFreezeFile, []byte(strings.Join(got, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	raw, err := os.ReadFile(apiFreezeFile)
	if err != nil {
		t.Fatalf("%v (run go test -run TestAPIFreeze . -update to create it)", err)
	}
	want := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	breaking, added := diffAPI(want, got)
	for _, l := range breaking {
		t.Errorf("breaking: %s", l)
	}
	if len(breaking) > 0 {
		t.Errorf("the frozen v1.0 API changed incompatibly; see docs/stability.md")
	}
	for _, l := range added {
		t.Errorf("not in %s: %s", apiFreezeFile, l)
	}
	if len(added) > 0 {
		t.Errorf("additive API changes: record them with go test -run TestAPIFreeze . -update")
	}
}

// TestAPIFreezeDetectsChanges proves the snapshot catches changed, removed,
// and added interface methods (declared or embedded), a var whose inferred
// type changes, and a const whose value changes through an unexported
// const, and treats a new function as additive.
func TestAPIFreezeDetectsChanges(t *testing.T) {
	src, err := os.ReadFile("storage/storage.go")
	if err != nil {
		t.Fatal(err)
	}
	const put = "Put(ctx context.Context, key string, r io.Reader) error"
	if !bytes.Contains(src, []byte(put)) {
		t.Fatalf("storage.go no longer declares %q", put)
	}
	const lister = "\ntype ProbeLister interface{ List(ctx context.Context) ([]string, error) }\n"
	cases := []struct {
		name         string
		base         func(string) string
		edit         func(string) string
		wantBreaking string
		wantAdditive string
	}{
		{
			name: "changed method",
			edit: func(s string) string {
				return strings.Replace(s, put, "Put(ctx context.Context, key string, r io.Reader, size int64) error", 1)
			},
			wantBreaking: "removed or changed: storage: imethod Store.Put(context.Context, string, io.Reader) error",
		},
		{
			name:         "removed method",
			edit:         func(s string) string { return strings.Replace(s, put, "", 1) },
			wantBreaking: "removed or changed: storage: imethod Store.Put(context.Context, string, io.Reader) error",
		},
		{
			name: "method added to a frozen interface",
			edit: func(s string) string {
				return strings.Replace(s, put, put+"\n\tList(ctx context.Context) ([]string, error)", 1)
			},
			wantBreaking: "storage: imethod Store.List(context.Context) ([]string, error)",
		},
		{
			name: "interface embedded in a frozen interface",
			base: func(s string) string { return s + lister },
			edit: func(s string) string {
				return strings.Replace(s, put, put+"\n\tProbeLister", 1) + lister
			},
			wantBreaking: "storage: imethod Store.List(context.Context) ([]string, error)",
		},
		{
			name:         "inferred var type",
			base:         func(s string) string { return s + "\nvar Probe = 1\n" },
			edit:         func(s string) string { return s + "\nvar Probe = \"a\"\n" },
			wantBreaking: "removed or changed: storage: var Probe int",
		},
		{
			name:         "const value through an unexported const",
			base:         func(s string) string { return s + "\nconst probe = 1\n\nconst Probe = probe\n" },
			edit:         func(s string) string { return s + "\nconst probe = 2\n\nconst Probe = probe\n" },
			wantBreaking: "removed or changed: storage: const Probe untyped int = 1",
		},
		{
			name:         "new function",
			edit:         func(s string) string { return s + "\nfunc NewThing() int { return 0 }\n" },
			wantAdditive: "storage: func NewThing() int",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			base := packageAPI(t, "storage")
			if c.base != nil {
				base = packageAPI(t, editedCopy(t, "storage", c.base))
			}
			got := packageAPI(t, editedCopy(t, "storage", c.edit))
			breaking, added := diffAPI(base, got)
			if c.wantBreaking != "" && !slices.Contains(breaking, c.wantBreaking) {
				t.Errorf("breaking = %q, want it to contain %q", breaking, c.wantBreaking)
			}
			if c.wantBreaking == "" && len(breaking) > 0 {
				t.Errorf("breaking = %q, want none", breaking)
			}
			if c.wantAdditive != "" && !slices.Equal(added, []string{c.wantAdditive}) {
				t.Errorf("added = %q, want [%q]", added, c.wantAdditive)
			}
		})
	}
}

// editedCopy copies the Go files of the frozen package dir into a temp
// directory, with edit applied to dir/<base>.go.
func editedCopy(t *testing.T, dir string, edit func(string) string) apiSource {
	t.Helper()
	tmp := t.TempDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if e.Name() == filepath.Base(dir)+".go" {
			b = []byte(edit(string(b)))
		}
		if err := os.WriteFile(filepath.Join(tmp, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return apiSource{dir: tmp, pkg: dir}
}

// diffAPI splits the difference between two snapshots into breaking lines
// (gone from want, or a new method or embed on an interface want already
// has) and additive lines.
func diffAPI(want, got []string) (breaking, added []string) {
	have := map[string]bool{}
	for _, l := range got {
		have[l] = true
	}
	had := map[string]bool{}
	ifaces := map[string]bool{}
	for _, l := range want {
		had[l] = true
		if pkg, name, ok := ifaceDecl(l); ok {
			ifaces[pkg+"."+name] = true
		}
	}
	for _, l := range want {
		if !have[l] {
			breaking = append(breaking, "removed or changed: "+l)
		}
	}
	for _, l := range got {
		if had[l] {
			continue
		}
		if pkg, rest, ok := strings.Cut(l, ": imethod "); ok {
			if ifaces[pkg+"."+rest[:strings.IndexAny(rest, ". ")]] {
				breaking = append(breaking, l)
				continue
			}
		}
		added = append(added, l)
	}
	return breaking, added
}

func ifaceDecl(l string) (pkg, name string, ok bool) {
	pkg, rest, ok := strings.Cut(l, ": type ")
	if !ok || !strings.HasSuffix(rest, " interface") {
		return "", "", false
	}
	return pkg, rest[:strings.IndexAny(rest, "[ ")], true
}

// apiSource is the source of a frozen package: pkg is its directory in this
// repository, dir where its files are read from.
type apiSource struct{ dir, pkg string }

var apiEnv = []string{"GOWORK=off", "CGO_ENABLED=0", "GOOS=linux", "GOARCH=amd64"}

// exportData maps every import path the frozen packages reach to its
// compiled export data, so type-checking resolves inferred var types,
// constant values, and embedded interfaces the way the compiler does.
// Packages of modules the root module requires are listed from the root;
// the others (ai, which the root must not require) from their own module.
var exportData = sync.OnceValues(func() (map[string]string, error) {
	rootMod, err := os.ReadFile("go.mod")
	if err != nil {
		return nil, err
	}
	var dirs []string
	byDir := map[string][]string{}
	for _, p := range frozenPackages {
		dir := moduleDirOf(p)
		if dir != "." && strings.Contains(string(rootMod), "\t"+root+"/"+dir+" ") {
			dir = "."
		}
		if _, ok := byDir[dir]; !ok {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], root+"/"+p)
	}
	m := map[string]string{}
	for _, dir := range dirs {
		if err := listExports(dir, byDir[dir], m); err != nil {
			return nil, err
		}
	}
	return m, nil
})

// moduleDirOf returns the directory of the module that holds the package
// in dir: the nearest one up with a go.mod.
func moduleDirOf(dir string) string {
	for d := dir; d != "."; d = filepath.Dir(d) {
		if _, err := os.Stat(filepath.Join(d, "go.mod")); err == nil {
			return d
		}
	}
	return "."
}

// listExports adds the export data of pkgs and their dependencies, listed
// from the module in dir, to m.
func listExports(dir string, pkgs []string, m map[string]string) error {
	tmp, err := os.MkdirTemp("", "fletch-api-freeze-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	modFile, err := writeLocalModFile(dir, tmp)
	if err != nil {
		return err
	}
	args := append([]string{"list", "-modfile=" + modFile, "-export", "-deps", "-f", "{{.ImportPath}}\t{{.Export}}"}, pkgs...)
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), apiEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("go list -export in %s: %v\n%s", dir, err, stderr.String())
	}
	for l := range strings.Lines(string(out)) {
		path, file, _ := strings.Cut(strings.TrimSpace(l), "\t")
		m[path] = file
	}
	return nil
}

// packageAPI type-checks a frozen package and lists its exported API, one
// sorted line per declaration, field, and method, each prefixed with the
// package directory. Files are selected as a CGO_ENABLED=0 linux/amd64
// build would select them.
func packageAPI[S string | apiSource](t *testing.T, src S) []string {
	t.Helper()
	var s apiSource
	switch v := any(src).(type) {
	case string:
		s = apiSource{dir: v, pkg: v}
	case apiSource:
		s = v
	}
	exports, err := exportData()
	if err != nil {
		t.Fatal(err)
	}
	ctx := build.Default
	ctx.GOOS, ctx.GOARCH, ctx.CgoEnabled = "linux", "amd64", false
	ctx.BuildTags = nil
	bp, err := ctx.ImportDir(s.dir, 0)
	if err != nil {
		t.Fatalf("%s: %v", s.dir, err)
	}
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range bp.GoFiles {
		f, err := parser.ParseFile(fset, filepath.Join(s.dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	conf := types.Config{
		Importer: importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
			file, ok := exports[path]
			if !ok || file == "" {
				return nil, fmt.Errorf("no export data for %s", path)
			}
			return os.Open(file)
		}),
		Sizes: types.SizesFor("gc", "amd64"),
		// Edited copies may no longer compile (an implementation misses
		// a changed method); their declarations still type-check.
		Error: func(err error) {
			if s.dir == s.pkg {
				t.Errorf("%s: %v", s.dir, err)
			}
		},
	}
	pkg, _ := conf.Check(root+"/"+s.pkg, fset, files, nil)
	if t.Failed() {
		t.FailNow()
	}
	w := apiWriter{pkg: pkg}
	var lines []string
	add := func(format string, args ...any) { lines = append(lines, s.pkg+": "+fmt.Sprintf(format, args...)) }
	scope := pkg.Scope()
	for _, name := range scope.Names() {
		switch o := scope.Lookup(name).(type) {
		case *types.Const:
			if o.Exported() {
				add("const %s %s = %s", name, w.typ(o.Type()), o.Val().ExactString())
			}
		case *types.Var:
			if o.Exported() {
				add("var %s %s", name, w.typ(o.Type()))
			}
		case *types.Func:
			if o.Exported() {
				sig := o.Type().(*types.Signature)
				add("func %s%s%s", name, w.typeParams(sig.TypeParams()), w.signature(sig))
			}
		case *types.TypeName:
			if !o.Exported() {
				continue
			}
			if a, ok := o.Type().(*types.Alias); ok {
				add("type %s%s = %s", name, w.typeParams(a.TypeParams()), w.typ(a.Rhs()))
				continue
			}
			named := o.Type().(*types.Named)
			tp := w.typeParams(named.TypeParams())
			switch u := named.Underlying().(type) {
			case *types.Interface:
				add("type %s%s interface", name, tp)
				for i := range u.NumEmbeddeds() {
					add("imethod %s embeds %s", name, w.typ(u.EmbeddedType(i)))
				}
				for m := range u.Methods() {
					add("imethod %s.%s%s", name, m.Name(), w.signature(m.Signature()))
				}
			case *types.Struct:
				add("type %s%s struct", name, tp)
				for i := range u.NumFields() {
					f := u.Field(i)
					switch {
					case f.Embedded():
						add("field %s embeds %s%s", name, w.typ(f.Type()), tag(u.Tag(i)))
					case f.Exported():
						add("field %s.%s %s%s", name, f.Name(), w.typ(f.Type()), tag(u.Tag(i)))
					}
				}
			default:
				add("type %s%s %s", name, tp, w.typ(u))
			}
			for m := range named.Methods() {
				if !m.Exported() {
					continue
				}
				sig := m.Signature()
				ptr := ""
				if _, ok := sig.Recv().Type().(*types.Pointer); ok {
					ptr = "*"
				}
				add("method (%s%s) %s%s", ptr, name, m.Name(), w.signature(sig))
			}
		}
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

func tag(s string) string {
	if s == "" {
		return ""
	}
	return " `" + s + "`"
}

// apiWriter prints types relative to pkg, with module packages shortened to
// their directory and parameter names dropped, since callers cannot depend
// on them.
type apiWriter struct{ pkg *types.Package }

func (w apiWriter) typ(t types.Type) string {
	switch t := t.(type) {
	case *types.Basic:
		return t.Name()
	case *types.Named:
		return w.object(t.Obj(), t.TypeArgs())
	case *types.Alias:
		return w.object(t.Obj(), t.TypeArgs())
	case *types.TypeParam:
		return t.Obj().Name()
	case *types.Pointer:
		return "*" + w.typ(t.Elem())
	case *types.Slice:
		return "[]" + w.typ(t.Elem())
	case *types.Array:
		return fmt.Sprintf("[%d]%s", t.Len(), w.typ(t.Elem()))
	case *types.Map:
		return "map[" + w.typ(t.Key()) + "]" + w.typ(t.Elem())
	case *types.Chan:
		switch t.Dir() {
		case types.SendOnly:
			return "chan<- " + w.typ(t.Elem())
		case types.RecvOnly:
			return "<-chan " + w.typ(t.Elem())
		}
		if c, ok := t.Elem().(*types.Chan); ok && c.Dir() == types.RecvOnly {
			return "chan (" + w.typ(c) + ")"
		}
		return "chan " + w.typ(t.Elem())
	case *types.Signature:
		return "func" + w.signature(t)
	case *types.Struct:
		var fs []string
		for i := range t.NumFields() {
			f := t.Field(i)
			s := w.typ(f.Type())
			if !f.Embedded() {
				s = f.Name() + " " + s
			}
			fs = append(fs, s+tag(t.Tag(i)))
		}
		return "struct{ " + strings.Join(fs, "; ") + " }"
	case *types.Interface:
		if t.IsImplicit() && t.NumEmbeddeds() == 1 {
			return w.typ(t.EmbeddedType(0))
		}
		var ms []string
		for i := range t.NumEmbeddeds() {
			if _, ok := t.EmbeddedType(i).Underlying().(*types.Interface); !ok {
				ms = append(ms, w.typ(t.EmbeddedType(i)))
			}
		}
		for m := range t.Methods() {
			ms = append(ms, m.Name()+w.signature(m.Signature()))
		}
		if len(ms) == 0 {
			return "interface{}"
		}
		return "interface{ " + strings.Join(ms, "; ") + " }"
	case *types.Union:
		var terms []string
		for i := range t.Len() {
			term := t.Term(i)
			s := w.typ(term.Type())
			if term.Tilde() {
				s = "~" + s
			}
			terms = append(terms, s)
		}
		return strings.Join(terms, " | ")
	}
	return types.TypeString(t, nil)
}

func (w apiWriter) object(obj *types.TypeName, args *types.TypeList) string {
	name := obj.Name()
	if p := obj.Pkg(); p != nil && p.Path() != w.pkg.Path() {
		name = strings.TrimPrefix(p.Path(), root+"/") + "." + name
	}
	if args.Len() == 0 {
		return name
	}
	var as []string
	for a := range args.Types() {
		as = append(as, w.typ(a))
	}
	return name + "[" + strings.Join(as, ", ") + "]"
}

func (w apiWriter) signature(sig *types.Signature) string {
	var ps []string
	for i, p := range slices.Collect(sig.Params().Variables()) {
		if sig.Variadic() && i == sig.Params().Len()-1 {
			ps = append(ps, "..."+w.typ(p.Type().(*types.Slice).Elem()))
			continue
		}
		ps = append(ps, w.typ(p.Type()))
	}
	s := "(" + strings.Join(ps, ", ") + ")"
	var rs []string
	for r := range sig.Results().Variables() {
		rs = append(rs, w.typ(r.Type()))
	}
	switch len(rs) {
	case 0:
		return s
	case 1:
		return s + " " + rs[0]
	}
	return s + " (" + strings.Join(rs, ", ") + ")"
}

func (w apiWriter) typeParams(tps *types.TypeParamList) string {
	if tps.Len() == 0 {
		return ""
	}
	var ps []string
	for tp := range tps.TypeParams() {
		ps = append(ps, tp.Obj().Name()+" "+w.typ(tp.Constraint()))
	}
	return "[" + strings.Join(ps, ", ") + "]"
}
