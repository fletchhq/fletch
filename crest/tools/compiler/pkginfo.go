package compiler

import (
	goast "go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"unicode"
)

// pkgInfo is what the compiler learns from the Go files next to a template:
// enough to bind a template to its type without type-checking.
type pkgInfo struct {
	name   string
	types  map[string]*typeInfo
	consts map[string]constant.Value
}

// constSpec is a package-level const before evaluation.
type constSpec struct {
	expr goast.Expr
	iota int64
}

type typeInfo struct {
	name    string
	pos     token.Position
	recv    string
	ptr     bool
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
	info := &pkgInfo{types: map[string]*typeInfo{}, consts: map[string]constant.Value{}}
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
			ti.recv = m.recv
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
