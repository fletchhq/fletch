package compiler

import (
	goast "go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

// pkgInfo is what the compiler learns from the Go files next to a template:
// enough to bind a template to its type without type-checking.
type pkgInfo struct {
	name  string
	types map[string]*typeInfo
}

type typeInfo struct {
	name    string
	pos     token.Position
	recv    string
	ptr     bool
	signals []signalField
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
	info := &pkgInfo{types: map[string]*typeInfo{}}
	fset := token.NewFileSet()
	type method struct {
		typ, recv string
		ptr       bool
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
				for _, s := range d.Specs {
					ts, ok := s.(*goast.TypeSpec)
					if !ok {
						continue
					}
					ti := &typeInfo{name: ts.Name.Name, pos: fset.Position(ts.Pos())}
					if st, ok := ts.Type.(*goast.StructType); ok {
						ti.signals = signalFields(st)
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
					methods = append(methods, method{typ: id.Name, recv: d.Recv.List[0].Names[0].Name, ptr: ptr})
				}
			}
		}
	}
	for _, m := range methods {
		ti := info.types[m.typ]
		if ti == nil {
			continue
		}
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
	return info, nil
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
