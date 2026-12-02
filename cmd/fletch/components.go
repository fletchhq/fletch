package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/ax"
)

// pkgScan is one parsed Go package directory of the app.
type pkgScan struct {
	dir     string
	rel     string
	pkgPath string
	types   map[string]*componentType
	order   []string
}

type componentType struct {
	file    string
	imports map[string]string
	spec    *ast.TypeSpec
	methods map[string]bool
}

type componentScanner struct {
	root, module string
	pkgs         map[string]*pkgScan
}

// scanComponents lists every Crest component under root: a type with a
// RenderSlots or Render method, or with a .crest template next to it.
// Aliases such as `type Badge = ui.Badge` take the props and template of the
// type they name when that type is in the module.
func scanComponents(root string, withProps bool) ([]ax.ComponentDetail, error) {
	st, err := os.Stat(root)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", root)
	}
	s := &componentScanner{root: root, module: moduleAt(root), pkgs: map[string]*pkgScan{}}
	out := []ax.ComponentDetail{}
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
		pkg, err := s.load(filepath.ToSlash(rel))
		if err != nil || pkg == nil {
			return err
		}
		for _, n := range pkg.order {
			t := pkg.types[n]
			d, ok := s.detail(pkg, t, withProps)
			if ok {
				out = append(out, d)
			}
		}
		return nil
	})
	slices.SortFunc(out, func(a, b ax.ComponentDetail) int {
		if c := strings.Compare(a.Package, b.Package); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return out, err
}

func (s *componentScanner) load(rel string) (*pkgScan, error) {
	if p, ok := s.pkgs[rel]; ok {
		return p, nil
	}
	dir := filepath.Join(s.root, filepath.FromSlash(rel))
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, nil
	}
	pkg := &pkgScan{dir: dir, rel: rel, pkgPath: strings.TrimPrefix(path.Join(s.module, rel), "/"), types: map[string]*componentType{}}
	s.pkgs[rel] = pkg
	fset := token.NewFileSet()
	var recvs []*ast.FuncDecl
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, n), nil, parser.ParseComments)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", filepath.ToSlash(filepath.Join(rel, n)), err)
		}
		imports := map[string]string{}
		for _, im := range f.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			name := path.Base(p)
			if im.Name != nil {
				name = im.Name.Name
			}
			imports[name] = p
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					if ts, ok := sp.(*ast.TypeSpec); ok {
						if ts.Doc == nil && len(d.Specs) == 1 {
							ts.Doc = d.Doc
						}
						pkg.types[ts.Name.Name] = &componentType{file: n, imports: imports, spec: ts, methods: map[string]bool{}}
						pkg.order = append(pkg.order, ts.Name.Name)
					}
				}
			case *ast.FuncDecl:
				if d.Recv != nil && len(d.Recv.List) == 1 {
					recvs = append(recvs, d)
				}
			}
		}
	}
	for _, fn := range recvs {
		if t := pkg.types[recvName(fn.Recv.List[0].Type)]; t != nil {
			t.methods[fn.Name.Name] = true
		}
	}
	return pkg, nil
}

// template returns the .crest file paired with a type, relative to root.
func (s *componentScanner) template(pkg *pkgScan, t *componentType) string {
	for _, stem := range []string{strings.TrimSuffix(t.file, ".go"), snake(t.spec.Name.Name)} {
		stem = strings.TrimSuffix(stem, "_crest")
		if _, err := os.Stat(filepath.Join(pkg.dir, stem+".crest")); err == nil {
			return path.Join(pkg.rel, stem+".crest")
		}
	}
	return ""
}

func (s *componentScanner) detail(pkg *pkgScan, t *componentType, withProps bool) (ax.ComponentDetail, bool) {
	name := t.spec.Name.Name
	d := ax.ComponentDetail{Name: name, Package: pkg.pkgPath, File: path.Join(pkg.rel, t.file)}
	cur, curPkg := t, pkg
	for hop := 0; hop < 8 && cur.spec.Assign.IsValid(); hop++ {
		next, nextPkg, ref := s.resolveAlias(curPkg, cur)
		if d.AliasOf == "" {
			d.AliasOf = ref
		}
		if next == nil {
			break
		}
		cur, curPkg = next, nextPkg
	}
	tpl := s.template(curPkg, cur)
	isComponent := tpl != "" || cur.methods["RenderSlots"] || cur.methods["Render"]
	if !isComponent {
		return d, false
	}
	d.Template = tpl
	d.Kind = string(ax.KindStatic)
	if cur.methods["Mount"] {
		d.Kind = string(ax.KindLive)
	}
	if withProps && cur != nil && !cur.spec.Assign.IsValid() {
		d.Props = structProps(cur.spec)
	}
	return d, true
}

// resolveAlias follows `type A = B` or `type A = pkg.B` to the type it
// names, when that type is in the module. ref is the alias target as written.
func (s *componentScanner) resolveAlias(pkg *pkgScan, t *componentType) (*componentType, *pkgScan, string) {
	switch x := t.spec.Type.(type) {
	case *ast.Ident:
		return pkg.types[x.Name], pkg, x.Name
	case *ast.SelectorExpr:
		id, ok := x.X.(*ast.Ident)
		if !ok {
			return nil, nil, ""
		}
		imp := t.imports[id.Name]
		ref := id.Name + "." + x.Sel.Name
		if imp == "" || s.module == "" || !strings.HasPrefix(imp, s.module+"/") {
			if imp != "" {
				ref = imp + "." + x.Sel.Name
			}
			return nil, nil, ref
		}
		target, err := s.load(strings.TrimPrefix(imp, s.module+"/"))
		if err != nil || target == nil {
			return nil, nil, ref
		}
		return target.types[x.Sel.Name], target, imp + "." + x.Sel.Name
	}
	return nil, nil, ""
}

func structProps(ts *ast.TypeSpec) []ax.PropInfo {
	st, ok := ts.Type.(*ast.StructType)
	if !ok {
		return nil
	}
	var out []ax.PropInfo
	for _, f := range st.Fields.List {
		typ, err := exprString(f.Type)
		if err != nil {
			continue
		}
		tag := ""
		if f.Tag != nil {
			tag, _ = strconv.Unquote(f.Tag.Value)
		}
		doc := ""
		if f.Doc != nil {
			doc = strings.Join(strings.Fields(f.Doc.Text()), " ")
		}
		if len(f.Names) == 0 {
			if n := recvName(f.Type); ast.IsExported(n) {
				out = append(out, ax.PropInfo{Name: n, Type: typ, Embedded: true, Tag: tag, Doc: doc})
			}
			continue
		}
		for _, n := range f.Names {
			if n.IsExported() {
				out = append(out, ax.PropInfo{Name: n.Name, Type: typ, Tag: tag, Doc: doc})
			}
		}
	}
	return out
}

func printComponentDetails(w io.Writer, comps []ax.ComponentDetail) {
	for _, c := range comps {
		fmt.Fprintf(w, "%-24s %-6s %s", c.Name, c.Kind, c.Package)
		if c.Template != "" {
			fmt.Fprintf(w, "  %s", c.Template)
		}
		if c.AliasOf != "" {
			fmt.Fprintf(w, "  (= %s)", c.AliasOf)
		}
		fmt.Fprintln(w)
		for _, p := range c.Props {
			fmt.Fprintf(w, "    %-20s %s\n", p.Name, p.Type)
		}
	}
}
