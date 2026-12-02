package compiler

import (
	"bufio"
	goast "go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// pkgInfo is what the compiler learns from the Go files next to a template:
// enough to bind a template to its type without type-checking.
type pkgInfo struct {
	name    string
	dir     string
	types   map[string]*typeInfo
	consts  map[string]constant.Value
	imports []importSpec
	deps    map[string]*pkgInfo
}

// importSpec is one import of the package's Go files. name is the explicit
// name, "" when there is none.
type importSpec struct {
	name, path string
}

// constSpec is a package-level const before evaluation.
type constSpec struct {
	expr goast.Expr
	iota int64
}

type typeInfo struct {
	name string
	pos  token.Position
	recv string
	ptr  bool
	// recvFromMethod is set when recv is the receiver name of a method,
	// not the lower-case initial of name.
	recvFromMethod bool
	// alias is set for `type T = q.U` (q "" for the same package).
	alias   *typeRef
	signals []signalField
	// isStruct is set for struct types; fields then lists every named
	// field. methods maps a method name to its parameter types.
	isStruct bool
	fields   []fieldInfo
	methods  map[string][]string
}

// fieldInfo is a struct field as written: its Go type and its tag.
type fieldInfo struct {
	name string
	typ  string
	tag  reflect.StructTag
}

func (t *typeInfo) field(name string) (fieldInfo, bool) {
	for _, f := range t.fields {
		if f.name == name {
			return f, true
		}
	}
	return fieldInfo{}, false
}

func (t *typeInfo) fieldNames() []string {
	var out []string
	for _, f := range t.fields {
		out = append(out, f.name)
	}
	return out
}

type typeRef struct{ qual, name string }

type signalField struct {
	field string
	id    int
}

func isBuildHostFile(src []byte) bool {
	head := string(src)
	if i := strings.Index(head, "\npackage "); i >= 0 {
		head = head[:i]
	}
	return strings.Contains(head, "//go:build crestbuild") || strings.Contains(head, "//go:build fletchbuild")
}

func loadPackage(dir string) (*pkgInfo, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	info := &pkgInfo{dir: dir, types: map[string]*typeInfo{}, consts: map[string]constant.Value{}}
	seenImport := map[importSpec]bool{}
	specs := map[string]constSpec{}
	fset := token.NewFileSet()
	type method struct {
		typ, recv, name string
		ptr             bool
		params          []string
	}
	var methods []method
	for _, f := range files {
		if strings.HasSuffix(f, "_crest.go") || strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		if isBuildHostFile(src) {
			continue
		}
		file, err := parser.ParseFile(fset, f, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		info.name = file.Name.Name
		for _, is := range file.Imports {
			spec := importSpec{path: strings.Trim(is.Path.Value, "`\"")}
			if is.Name != nil {
				spec.name = is.Name.Name
			}
			if !seenImport[spec] {
				seenImport[spec] = true
				info.imports = append(info.imports, spec)
			}
		}
		for _, d := range file.Decls {
			switch d := d.(type) {
			case *goast.GenDecl:
				if d.Tok == token.CONST {
					collectConsts(d, specs)
					continue
				}
				for _, s := range d.Specs {
					ts, ok := s.(*goast.TypeSpec)
					if !ok {
						continue
					}
					ti := &typeInfo{name: ts.Name.Name, pos: fset.Position(ts.Pos()), methods: map[string][]string{}}
					if ts.Assign.IsValid() {
						switch x := ts.Type.(type) {
						case *goast.Ident:
							ti.alias = &typeRef{name: x.Name}
						case *goast.SelectorExpr:
							if q, ok := x.X.(*goast.Ident); ok {
								ti.alias = &typeRef{qual: q.Name, name: x.Sel.Name}
							}
						}
					}
					if st, ok := ts.Type.(*goast.StructType); ok {
						ti.signals = signalFields(st)
						ti.isStruct = true
						ti.fields = structFields(fset, st)
					}
					info.types[ti.name] = ti
				}
			case *goast.FuncDecl:
				if d.Recv == nil || len(d.Recv.List) == 0 || len(d.Recv.List[0].Names) == 0 {
					continue
				}
				t := d.Recv.List[0].Type
				star, ptr := t.(*goast.StarExpr)
				if ptr {
					t = star.X
				}
				if id, ok := t.(*goast.Ident); ok {
					var params []string
					for _, f := range d.Type.Params.List {
						n := len(f.Names)
						if n == 0 {
							n = 1
						}
						for range n {
							params = append(params, printNode(fset, f.Type))
						}
					}
					methods = append(methods, method{typ: id.Name, recv: d.Recv.List[0].Names[0].Name, name: d.Name.Name, ptr: ptr, params: params})
				}
			}
		}
	}
	for _, m := range methods {
		ti := info.types[m.typ]
		if ti == nil {
			continue
		}
		ti.methods[m.name] = m.params
		if ti.recv == "" && m.recv != "_" {
			ti.recv, ti.recvFromMethod = m.recv, true
		}
		ti.ptr = ti.ptr || m.ptr
	}
	for _, ti := range info.types {
		if ti.recv == "" {
			ti.recv = string(unicode.ToLower(rune(ti.name[0])))
		}
	}
	resolveConsts(specs, info.consts)
	return info, nil
}

// collectConsts records each named const of d with its expression and
// iota, repeating the previous expression list where a spec omits it.
func collectConsts(d *goast.GenDecl, specs map[string]constSpec) {
	var last []goast.Expr
	for i, s := range d.Specs {
		vs, ok := s.(*goast.ValueSpec)
		if !ok {
			continue
		}
		if len(vs.Values) > 0 {
			last = vs.Values
		}
		for j, n := range vs.Names {
			if n.Name != "_" && j < len(last) {
				specs[n.Name] = constSpec{expr: last[j], iota: int64(i)}
			}
		}
	}
}

// resolveConsts evaluates every spec it can; consts whose value depends on
// anything but literals and other consts of the package are left out.
func resolveConsts(specs map[string]constSpec, out map[string]constant.Value) {
	visiting := map[string]bool{}
	var lookup func(string) (constant.Value, bool)
	lookup = func(name string) (constant.Value, bool) {
		if v, ok := out[name]; ok {
			return v, true
		}
		s, ok := specs[name]
		if !ok || visiting[name] {
			return nil, false
		}
		visiting[name] = true
		defer delete(visiting, name)
		v, ok := evalConst(s.expr, s.iota, lookup)
		if ok {
			out[name] = v
		}
		return v, ok
	}
	for name := range specs {
		lookup(name)
	}
}

// evalConst folds a constant expression. iota < 0 means outside a const
// declaration.
func evalConst(e goast.Expr, iota int64, lookup func(string) (constant.Value, bool)) (v constant.Value, ok bool) {
	defer func() {
		if recover() != nil {
			v, ok = nil, false
		}
	}()
	switch x := e.(type) {
	case *goast.BasicLit:
		v := constant.MakeFromLiteral(x.Value, x.Kind, 0)
		return v, v.Kind() != constant.Unknown
	case *goast.Ident:
		switch {
		case x.Name == "true" || x.Name == "false":
			return constant.MakeBool(x.Name == "true"), true
		case x.Name == "iota" && iota >= 0:
			return constant.MakeInt64(iota), true
		}
		return lookup(x.Name)
	case *goast.ParenExpr:
		return evalConst(x.X, iota, lookup)
	case *goast.UnaryExpr:
		v, ok := evalConst(x.X, iota, lookup)
		if !ok {
			return nil, false
		}
		return constant.UnaryOp(x.Op, v, 0), true
	case *goast.BinaryExpr:
		l, ok := evalConst(x.X, iota, lookup)
		if !ok {
			return nil, false
		}
		r, ok := evalConst(x.Y, iota, lookup)
		if !ok {
			return nil, false
		}
		switch x.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
			return constant.MakeBool(constant.Compare(l, x.Op, r)), true
		case token.SHL, token.SHR:
			n, exact := constant.Uint64Val(r)
			if !exact {
				return nil, false
			}
			return constant.Shift(l, x.Op, uint(n)), true
		case token.QUO:
			if l.Kind() == constant.Int && r.Kind() == constant.Int {
				return constant.BinaryOp(l, token.QUO_ASSIGN, r), true
			}
		}
		return constant.BinaryOp(l, x.Op, r), true
	}
	return nil, false
}

// signalFields lists struct fields whose type is Local[T] or Shared[T]
// (from crest/slot or the live aliases), numbered in declaration order.
func signalFields(st *goast.StructType) []signalField {
	var out []signalField
	for _, f := range st.Fields.List {
		ix, ok := f.Type.(*goast.IndexExpr)
		if !ok {
			continue
		}
		name := ""
		switch x := ix.X.(type) {
		case *goast.SelectorExpr:
			name = x.Sel.Name
		case *goast.Ident:
			name = x.Name
		}
		if name != "Local" && name != "Shared" {
			continue
		}
		for _, n := range f.Names {
			out = append(out, signalField{field: n.Name, id: len(out)})
		}
	}
	return out
}

// structFields lists the named fields of st, and the type name of each
// embedded field as its name.
func structFields(fset *token.FileSet, st *goast.StructType) []fieldInfo {
	var out []fieldInfo
	for _, f := range st.Fields.List {
		var tag reflect.StructTag
		if f.Tag != nil {
			if v, err := strconv.Unquote(f.Tag.Value); err == nil {
				tag = reflect.StructTag(v)
			}
		}
		typ := printNode(fset, f.Type)
		if len(f.Names) == 0 {
			name := strings.TrimPrefix(typ, "*")
			if i := strings.LastIndexByte(name, '.'); i >= 0 {
				name = name[i+1:]
			}
			out = append(out, fieldInfo{name: name, typ: typ, tag: tag})
			continue
		}
		for _, n := range f.Names {
			out = append(out, fieldInfo{name: n.Name, typ: typ, tag: tag})
		}
	}
	return out
}

// typeNameFor maps a template file name to its Go type: task_board.crest
// binds to TaskBoard.
func typeNameFor(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), ".crest")
	var b strings.Builder
	for _, part := range strings.FieldsFunc(base, func(r rune) bool { return r == '_' || r == '-' || r == '.' }) {
		b.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return b.String()
}

// importFor returns the import of this package's Go files that the
// qualifier q names: an import named q, else an unnamed or blank import
// whose path ends in q.
func (p *pkgInfo) importFor(q string) (importSpec, bool) {
	for _, im := range p.imports {
		if im.name == q {
			return im, true
		}
	}
	for _, im := range p.imports {
		if (im.name == "" || im.name == "_") && importName(im.path) == q {
			return im, true
		}
	}
	return importSpec{}, false
}

// importName guesses a package's name from its import path: the last
// element, skipping a /vN major version and cutting a .vN suffix.
func importName(ip string) string {
	base := path.Base(ip)
	if len(base) > 1 && base[0] == 'v' && strings.Trim(base[1:], "0123456789") == "" {
		base = path.Base(path.Dir(ip))
	}
	if i := strings.IndexByte(base, '.'); i > 0 {
		base = base[:i]
	}
	return base
}

// dep loads the package with import path ip, once. It is nil when the
// package cannot be found or parsed.
func (p *pkgInfo) dep(ip string) *pkgInfo {
	if d, ok := p.deps[ip]; ok {
		return d
	}
	if p.deps == nil {
		p.deps = map[string]*pkgInfo{}
	}
	var d *pkgInfo
	if dir := importDir(p.dir, ip); dir != "" {
		d, _ = loadPackage(dir)
	}
	p.deps[ip] = d
	return d
}

// importDir finds the directory of import path ip as seen from dir: under
// the enclosing module's root when ip is in that module, else through
// `go list`, which knows replaces, workspaces, and the module cache.
func importDir(dir, ip string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if root, mod := moduleRoot(abs); mod != "" && (ip == mod || strings.HasPrefix(ip, mod+"/")) {
		d := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(ip, mod)))
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			return d
		}
	}
	cmd := exec.Command("go", "list", "-find", "-f", "{{.Dir}}", ip)
	cmd.Dir = abs
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// moduleRoot returns the directory of the go.mod enclosing dir and its
// module path.
func moduleRoot(dir string) (root, module string) {
	for d := dir; ; d = filepath.Dir(d) {
		if f, err := os.Open(filepath.Join(d, "go.mod")); err == nil {
			defer f.Close()
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if m, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "module "); ok {
					return d, strings.Trim(strings.TrimSpace(m), "\"`")
				}
			}
			return d, ""
		}
		if filepath.Dir(d) == d {
			return "", ""
		}
	}
}

// resolve follows aliases from t, declared in p, to the type they name.
// It is nil when a link cannot be loaded.
func (p *pkgInfo) resolve(t *typeInfo) *typeInfo {
	for range 8 {
		if t == nil || t.alias == nil {
			return t
		}
		q := p
		if t.alias.qual != "" {
			im, ok := p.importFor(t.alias.qual)
			if !ok {
				return nil
			}
			if q = p.dep(im.path); q == nil {
				return nil
			}
		}
		p, t = q, q.types[t.alias.name]
	}
	return nil
}

// exportedStructs lists the exported struct types of the package, sorted.
func (p *pkgInfo) exportedStructs() []string {
	var out []string
	for name, t := range p.types {
		if t.isStruct && goast.IsExported(name) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}
