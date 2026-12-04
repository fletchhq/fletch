package bindgen

import (
	"bytes"
	"fmt"
	goast "go/ast"
	"go/build"
	"go/parser"
	"go/printer"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

const (
	routerPath = "github.com/fletchhq/fletch/router"
	fletchPath = "github.com/fletchhq/fletch"
)

// baseContext is build.Default; a test clears its GOROOT to act as a
// -trimpath binary run with GOROOT unset.
var baseContext = build.Default

// loader parses the package being generated and, on demand, the packages
// whose structs its inputs embed.
type loader struct {
	fset             *token.FileSet
	dir              string
	modRoot, modPath string
	pkgs             map[string]*pkg
	cands            map[*structDecl][]*cand
	names            map[string]string
	// scopes holds, for each method signature, the package and imports of
	// the file that declares it.
	scopes map[*goast.FuncType]*structDecl

	gorootDir  string
	gorootDone bool
}

type pkg struct {
	path, name string
	structs    map[string]*structDecl
	order      []*structDecl
	methods    map[string]map[string]*goast.FuncType
	aliases    map[string]alias
	defined    map[string]bool
}

// alias is a type alias declaration and the file scope its type is read in.
type alias struct {
	typ   goast.Expr
	scope *structDecl
}

type structDecl struct {
	pkg     *pkg
	name    string
	file    string
	imports map[string]string
	// plain are the paths the file imports without a name, whose package
	// name may differ from the last path element.
	plain  []string
	fields []*goast.Field
}

// cand is a field of a struct or of a struct it embeds, at its promotion
// depth, as reflect.VisibleFields walks them.
type cand struct {
	name     string
	depth    int
	embedded bool
	ptr      bool
	typ      string
	tag      reflect.StructTag
	parent   *cand
	// For an embedded field: the package and type it names, and whether it
	// is router.Public.
	refPkg *pkg
	ref    string
	public bool
}

func newLoader(dir string) (*loader, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	l := &loader{fset: token.NewFileSet(), dir: abs, pkgs: map[string]*pkg{}, cands: map[*structDecl][]*cand{}, names: map[string]string{}, scopes: map[*goast.FuncType]*structDecl{}}
	for d := abs; ; d = filepath.Dir(d) {
		if b, err := os.ReadFile(filepath.Join(d, "go.mod")); err == nil {
			l.modRoot, l.modPath = d, moduleLine(b)
			break
		}
		if filepath.Dir(d) == d {
			break
		}
	}
	return l, nil
}

func moduleLine(gomod []byte) string {
	for _, line := range strings.Split(string(gomod), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			mod := strings.TrimSpace(rest)
			if u, err := strconv.Unquote(mod); err == nil {
				mod = u
			}
			return mod
		}
	}
	return ""
}

// load parses the Go files of dir, skipping tests, generated binders, and
// build hosts such as fletch.plugins.go.
func (l *loader) load(dir, path string) (*pkg, error) {
	if p, ok := l.pkgs[dir]; ok {
		return p, nil
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	p := &pkg{path: path, structs: map[string]*structDecl{}, methods: map[string]map[string]*goast.FuncType{}, aliases: map[string]alias{}, defined: map[string]bool{}}
	l.pkgs[dir] = p
	for _, fp := range paths {
		if strings.HasSuffix(fp, "_test.go") || isGenerated(fp) {
			continue
		}
		f, err := parser.ParseFile(l.fset, fp, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		if f.Name.Name == "main" && hasBuildTag(f) {
			continue
		}
		p.name = f.Name.Name
		imports := map[string]string{}
		var plain []string
		for _, im := range f.Imports {
			ip, _ := strconv.Unquote(im.Path.Value)
			name := ip[strings.LastIndex(ip, "/")+1:]
			if im.Name != nil {
				name = im.Name.Name
			} else {
				plain = append(plain, ip)
			}
			imports[name] = ip
		}
		scope := &structDecl{pkg: p, file: fp, imports: imports, plain: plain}
		for _, d := range f.Decls {
			switch d := d.(type) {
			case *goast.FuncDecl:
				if r := recvName(d); r != "" {
					if p.methods[r] == nil {
						p.methods[r] = map[string]*goast.FuncType{}
					}
					p.methods[r][d.Name.Name] = d.Type
					l.scopes[d.Type] = scope
				}
			case *goast.GenDecl:
				for _, s := range d.Specs {
					ts, ok := s.(*goast.TypeSpec)
					if !ok {
						continue
					}
					if ts.Assign.IsValid() {
						if ts.TypeParams == nil {
							p.aliases[ts.Name.Name] = alias{typ: ts.Type, scope: scope}
						}
					} else {
						p.defined[ts.Name.Name] = true
					}
					st, ok := ts.Type.(*goast.StructType)
					if !ok {
						continue
					}
					sd := &structDecl{pkg: p, name: ts.Name.Name, file: fp, imports: imports, plain: plain, fields: st.Fields.List}
					p.structs[sd.name] = sd
					p.order = append(p.order, sd)
				}
			}
		}
	}
	return p, nil
}

// importDir finds the directory of an import path: under the module root
// when the path is in the module, else through go/build. Standard library
// packages have no route input fields and are not loaded.
func (l *loader) importDir(path string) (string, error) {
	if l.modPath != "" && (path == l.modPath || strings.HasPrefix(path, l.modPath+"/")) {
		return filepath.Join(l.modRoot, filepath.FromSlash(strings.TrimPrefix(path, l.modPath))), nil
	}
	if first, _, _ := strings.Cut(path, "/"); !strings.Contains(first, ".") {
		return "", nil
	}
	ctx := baseContext
	ctx.Dir = l.dir
	if ctx.GOROOT == "" {
		ctx.GOROOT = l.goroot()
	}
	bp, err := ctx.Import(path, l.dir, build.FindOnly)
	if err != nil {
		return "", err
	}
	return bp.Dir, nil
}

// goroot asks the go command for GOROOT, once per loader. go/build only
// consults the go command for module imports when its GOROOT is set, and a
// -trimpath binary run with GOROOT unset leaves it empty.
func (l *loader) goroot() string {
	if l.gorootDone {
		return l.gorootDir
	}
	l.gorootDone = true
	cmd := exec.Command("go", "env", "GOROOT")
	cmd.Dir = l.dir
	if out, err := cmd.Output(); err == nil {
		l.gorootDir = strings.TrimSpace(string(out))
	}
	return l.gorootDir
}

// importPath finds the import of sd's file that name refers to: a named
// import, else a plain import whose package declares that name, which need
// not be the last element of its path. Plain imports whose last element is
// another name are only read when none matches.
func (l *loader) importPath(sd *structDecl, name string) (string, error) {
	p := sd.imports[name]
	if p != "" && !slices.Contains(sd.plain, p) {
		return p, nil
	}
	if p != "" {
		n, err := l.pkgName(p)
		if err != nil {
			return "", err
		}
		if n == name {
			return p, nil
		}
	}
	for _, q := range sd.plain {
		if q == p {
			continue
		}
		if n, err := l.pkgName(q); err == nil && n == name {
			return q, nil
		}
	}
	return "", nil
}

// pkgName is the name the package at an import path declares.
func (l *loader) pkgName(path string) (string, error) {
	if n, ok := l.names[path]; ok {
		return n, nil
	}
	n := path[strings.LastIndex(path, "/")+1:]
	if path == routerPath || path == fletchPath {
		return n, nil
	}
	dir, err := l.importDir(path)
	if err != nil {
		return "", err
	}
	if dir != "" {
		if bp, _ := build.ImportDir(dir, 0); bp != nil && bp.Name != "" {
			n = bp.Name
		}
	}
	l.names[path] = n
	return n, nil
}

// embedded resolves the type named by an embedded field of sd.
func (l *loader) embedded(sd *structDecl, e goast.Expr) (c *cand, err error) {
	c = &cand{embedded: true}
	if s, ok := e.(*goast.StarExpr); ok {
		c.ptr, e = true, s.X
	}
	generic := false
	switch g := e.(type) {
	case *goast.IndexExpr:
		generic, e = true, g.X
	case *goast.IndexListExpr:
		generic, e = true, g.X
	}
	switch e := e.(type) {
	case *goast.Ident:
		c.name, c.ref, c.refPkg = e.Name, e.Name, sd.pkg
		if generic {
			c.refPkg = nil
		}
		if e.Name == "Public" && sd.pkg.structs["Public"] == nil {
			c.public = true
		}
	case *goast.SelectorExpr:
		c.name, c.ref = e.Sel.Name, e.Sel.Name
		x, ok := e.X.(*goast.Ident)
		if !ok || generic {
			return c, nil
		}
		path, err := l.importPath(sd, x.Name)
		if err != nil {
			return nil, fmt.Errorf("embedded %s.%s: %w", x.Name, e.Sel.Name, err)
		}
		if path == "" {
			return c, nil
		}
		if path == routerPath || path == fletchPath {
			c.public = e.Sel.Name == "Public"
			return c, nil
		}
		dir, err := l.importDir(path)
		if err != nil {
			return nil, fmt.Errorf("embedded %s.%s: %w", x.Name, e.Sel.Name, err)
		}
		if dir == "" {
			return c, nil
		}
		if c.refPkg, err = l.load(dir, path); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// fields lists the fields of sd and of the structs it embeds, depth first
// in declaration order.
func (l *loader) fields(sd *structDecl) ([]*cand, error) {
	if cs, ok := l.cands[sd]; ok {
		return cs, nil
	}
	var out []*cand
	if err := l.walk(sd, 0, nil, map[*structDecl]bool{}, &out); err != nil {
		return nil, err
	}
	l.cands[sd] = out
	return out, nil
}

func (l *loader) walk(sd *structDecl, depth int, parent *cand, onPath map[*structDecl]bool, out *[]*cand) error {
	onPath[sd] = true
	defer delete(onPath, sd)
	for _, fl := range sd.fields {
		var tag reflect.StructTag
		if fl.Tag != nil {
			v, _ := strconv.Unquote(fl.Tag.Value)
			tag = reflect.StructTag(v)
		}
		if len(fl.Names) == 0 {
			c, err := l.embedded(sd, fl.Type)
			if err != nil {
				return fmt.Errorf("%s: %w", sd.name, err)
			}
			c.depth, c.tag, c.parent = depth, tag, parent
			*out = append(*out, c)
			if c.refPkg == nil {
				continue
			}
			if next := c.refPkg.structs[c.ref]; next != nil && !onPath[next] {
				if err := l.walk(next, depth+1, c, onPath, out); err != nil {
					return err
				}
			}
			continue
		}
		typ := fieldType(l.fset, sd, fl.Type)
		for _, n := range fl.Names {
			*out = append(*out, &cand{name: n.Name, depth: depth, typ: typ, tag: tag, parent: parent})
		}
	}
	return nil
}

// fieldType prints a field type, naming the multipart file types the same
// way whatever the file imports mime/multipart as.
func fieldType(fset *token.FileSet, sd *structDecl, e goast.Expr) string {
	slice := ""
	if a, ok := e.(*goast.ArrayType); ok && a.Len == nil {
		slice, e = "[]", a.Elt
	}
	if s, ok := e.(*goast.StarExpr); ok {
		if sel, ok := s.X.(*goast.SelectorExpr); ok && sel.Sel.Name == "FileHeader" {
			if x, ok := sel.X.(*goast.Ident); ok && sd.imports[x.Name] == "mime/multipart" {
				return slice + fileType
			}
		}
	}
	return slice + printExpr(fset, e)
}

const fileType = "*multipart.FileHeader"

// visible keeps the candidates that Go promotes: the shallowest of each
// name, and none of a name that is ambiguous at its shallowest depth.
func visible(cs []*cand) map[*cand]bool {
	byName := map[string][]*cand{}
	for _, c := range cs {
		byName[c.name] = append(byName[c.name], c)
	}
	out := map[*cand]bool{}
	for _, group := range byName {
		min := group[0].depth
		for _, c := range group {
			if c.depth < min {
				min = c.depth
			}
		}
		var top []*cand
		for _, c := range group {
			if c.depth == min {
				top = append(top, c)
			}
		}
		if len(top) == 1 {
			out[top[0]] = true
		}
	}
	return out
}

// method finds method m of *sd, declared on sd or promoted unambiguously
// from an embedded type, and its signature, which is nil for
// router.Public's Authorize.
func (l *loader) method(sd *structDecl, m string) (bool, *goast.FuncType, error) {
	if ft := sd.pkg.methods[sd.name][m]; ft != nil {
		return true, ft, nil
	}
	cs, err := l.fields(sd)
	if err != nil {
		return false, nil, err
	}
	best, n := -1, 0
	var win *cand
	consider := func(depth int, c *cand) {
		switch {
		case best < 0 || depth < best:
			best, n, win = depth, 1, c
		case depth == best:
			n++
		}
	}
	for _, c := range cs {
		if c.name == m {
			consider(c.depth, nil)
		}
		if c.embedded && (c.public && m == "Authorize" || c.refPkg != nil && c.refPkg.methods[c.ref][m] != nil) {
			consider(c.depth+1, c)
		}
	}
	if n != 1 || win == nil {
		return false, nil, nil
	}
	if win.refPkg == nil {
		return true, nil, nil
	}
	return true, win.refPkg.methods[win.ref][m], nil
}

// isFormLimiter reports whether ft is router.FormLimiter's
// MaxFormBytes() int64, the result written as int64 or as an alias of it.
func (l *loader) isFormLimiter(ft *goast.FuncType) bool {
	if ft == nil || ft.Params.NumFields() != 0 || ft.Results.NumFields() != 1 {
		return false
	}
	scope := l.scopes[ft]
	if scope == nil {
		return false
	}
	return l.isInt64(scope, ft.Results.List[0].Type, 0)
}

// isInt64 reports whether e, read in scope, denotes int64 itself, following
// type aliases in its package and in packages it imports. A defined type
// such as type Bytes int64 is distinct and is not int64.
func (l *loader) isInt64(scope *structDecl, e goast.Expr, hops int) bool {
	if hops > 32 {
		return false
	}
	switch e := e.(type) {
	case *goast.ParenExpr:
		return l.isInt64(scope, e.X, hops+1)
	case *goast.Ident:
		if a, ok := scope.pkg.aliases[e.Name]; ok {
			return l.isInt64(a.scope, a.typ, hops+1)
		}
		return e.Name == "int64" && !scope.pkg.defined[e.Name]
	case *goast.SelectorExpr:
		x, ok := e.X.(*goast.Ident)
		if !ok {
			return false
		}
		path, err := l.importPath(scope, x.Name)
		if err != nil || path == "" {
			return false
		}
		dir, err := l.importDir(path)
		if err != nil || dir == "" {
			return false
		}
		p, err := l.load(dir, path)
		if err != nil {
			return false
		}
		a, ok := p.aliases[e.Sel.Name]
		return ok && l.isInt64(a.scope, a.typ, hops+1)
	}
	return false
}

// hasBuildTag reports whether f has a //go:build line, which marks build
// hosts such as fletch.plugins.go.
func hasBuildTag(f *goast.File) bool {
	for _, cg := range f.Comments {
		if cg.Pos() > f.Package {
			break
		}
		for _, c := range cg.List {
			if strings.HasPrefix(c.Text, "//go:build") {
				return true
			}
		}
	}
	return false
}

func recvName(d *goast.FuncDecl) string {
	if d.Recv == nil || len(d.Recv.List) == 0 {
		return ""
	}
	t := d.Recv.List[0].Type
	if s, ok := t.(*goast.StarExpr); ok {
		t = s.X
	}
	if id, ok := t.(*goast.Ident); ok {
		return id.Name
	}
	return ""
}

func printExpr(fset *token.FileSet, e goast.Expr) string {
	var b bytes.Buffer
	printer.Fprint(&b, fset, e)
	return b.String()
}
