// Package diff reads nock schema files as Go source, orders their tables by
// foreign key, keeps the last generated state in snapshot.json, and turns
// the difference between the two into a SQL migration for SQLite or
// Postgres.
package diff

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/nock/schema"
)

// SchemaImport is the import path schema files use.
const SchemaImport = "github.com/fletchhq/fletch/nock/schema"

// Module is a directory whose schema.go declares tables.
type Module struct {
	// Dir is the slash path from the project root: "modules/listings" or
	// "database". It owns the module's tables.
	Dir string
	// SchemaDir is set when schema.go sits in a sub-package of Dir, such as
	// "modules/tours/schema", so the module's other packages can import the
	// generated tables. Generated code goes next to it.
	SchemaDir string
	// Package is the Go package name of schema.go.
	Package string
	// Declared lists the top-level names of the package's files other than
	// schema_gen.go, so generated code can avoid them.
	Declared []string
	// DeclaredIn maps each name in Declared to the file, relative to the
	// directory of schema.go, that declares it. ParseSource fills it for
	// schema.go; ParseProject adds the package's other files.
	DeclaredIn map[string]string
}

// Schema is every table of a project.
type Schema struct {
	Tables  []schema.TableSpec `json:"tables"`
	Modules []Module           `json:"-"`
}

// Table returns the table called name.
func (s *Schema) Table(name string) (*schema.TableSpec, bool) {
	for i := range s.Tables {
		if s.Tables[i].Name == name {
			return &s.Tables[i], true
		}
	}
	return nil, false
}

// SchemaFiles lists the schema files under root, sorted:
// modules/<name>/schema/schema.go and modules/<name>/schema.go, then
// database/schema.go.
func SchemaFiles(root string) ([]string, error) {
	sub, err := filepath.Glob(filepath.Join(root, "modules", "*", "schema", "schema.go"))
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(root, "modules", "*", "schema.go"))
	if err != nil {
		return nil, err
	}
	files = append(files, sub...)
	slices.Sort(files)
	if _, err := os.Stat(filepath.Join(root, "database", "schema.go")); err == nil {
		files = append(files, filepath.Join(root, "database", "schema.go"))
	}
	return files, nil
}

// ParseProject reads the files SchemaFiles lists under root. Nothing is
// compiled or run. Tables are sorted by name and validated: unique names,
// typed columns, known foreign key targets, and indexes on existing columns.
// A table's Module is the module that owns it, "modules/tours", even when
// its schema.go is in modules/tours/schema. A module may declare tables in
// only one of the two.
func ParseProject(root string) (*Schema, error) {
	files, err := SchemaFiles(root)
	if err != nil {
		return nil, err
	}
	out := &Schema{}
	declares := map[string]bool{}
	for _, f := range files {
		src, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(f))
		mod := filepath.ToSlash(rel)
		schemaDir := ""
		if strings.HasPrefix(mod, "modules/") && path.Base(mod) == "schema" && strings.Count(mod, "/") == 2 {
			schemaDir, mod = mod, path.Dir(mod)
		}
		tables, info, err := ParseSource(f, src, mod)
		if err != nil {
			return nil, err
		}
		info.SchemaDir = schemaDir
		out.Tables = append(out.Tables, tables...)
		if len(tables) > 0 {
			if declares[mod] {
				return nil, fmt.Errorf("%s declares tables in both schema.go and schema/schema.go; keep one", mod)
			}
			declares[mod] = true
			if mod != "database" {
				if err := addPackageDecls(&info, filepath.Dir(f)); err != nil {
					return nil, err
				}
			}
			out.Modules = append(out.Modules, info)
		}
	}
	if err := out.Validate(); err != nil {
		return nil, err
	}
	return out, nil
}

// ParseSource reads the tables declared in one schema file. filename is used
// in error positions; module is recorded as each table's owner.
func ParseSource(filename string, src []byte, module string) ([]schema.TableSpec, Module, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, Module{}, err
	}
	info := Module{Dir: module, Package: f.Name.Name}
	info.addDecls(f, filepath.Base(filename))
	alias := ""
	for _, im := range f.Imports {
		if p, _ := strconv.Unquote(im.Path.Value); p == SchemaImport {
			alias = "schema"
			if im.Name != nil {
				alias = im.Name.Name
			}
		}
	}
	if alias == "" {
		return nil, info, nil
	}
	if alias == "." || alias == "_" {
		return nil, info, fmt.Errorf("%s: import %s with a name, not %q", filename, SchemaImport, alias)
	}
	ev := &evaluator{fset: fset, alias: alias, consts: map[string]reflect.Value{}}
	ev.collectConsts(f)

	inner := map[*ast.CallExpr]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				if x, ok := ast.Unparen(sel.X).(*ast.CallExpr); ok {
					inner[x] = true
				}
			}
		}
		return true
	})
	var tables []schema.TableSpec
	var evalErr error
	ast.Inspect(f, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok || evalErr != nil || inner[c] || !ev.rootedAtTable(c) {
			return evalErr == nil
		}
		v, err := ev.eval(c)
		if err != nil {
			evalErr = err
			return false
		}
		td, ok := v.Interface().(*schema.TableDef)
		if !ok {
			evalErr = ev.errorf(c, "expected a table, got %s", v.Type())
			return false
		}
		spec := td.Spec()
		spec.Module = module
		tables = append(tables, spec)
		return false
	})
	return tables, info, evalErr
}

func (m *Module) addDecls(f *ast.File, file string) {
	add := func(name string) {
		if name == "_" {
			return
		}
		if m.DeclaredIn == nil {
			m.DeclaredIn = map[string]string{}
		}
		if _, ok := m.DeclaredIn[name]; !ok {
			m.Declared = append(m.Declared, name)
			m.DeclaredIn[name] = file
		}
	}
	for _, d := range f.Decls {
		switch d := d.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil {
				add(d.Name.Name)
			}
		case *ast.GenDecl:
			for _, s := range d.Specs {
				switch s := s.(type) {
				case *ast.ValueSpec:
					for _, n := range s.Names {
						add(n.Name)
					}
				case *ast.TypeSpec:
					add(s.Name.Name)
				}
			}
		}
	}
}

// addPackageDecls records the top-level names of the other files of the
// schema's package in dir. schema_gen.go is skipped since gen rewrites it,
// and so are files of another package, such as external _test packages,
// and files that do not parse, which the compiler reports.
func addPackageDecls(m *Module, dir string) error {
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return err
	}
	slices.Sort(files)
	fset := token.NewFileSet()
	for _, p := range files {
		base := filepath.Base(p)
		if base == "schema.go" || base == "schema_gen.go" {
			continue
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err == nil && f.Name.Name == m.Package {
			m.addDecls(f, base)
		}
	}
	return nil
}

type evaluator struct {
	fset   *token.FileSet
	alias  string
	consts map[string]reflect.Value
}

func (ev *evaluator) errorf(n ast.Node, format string, args ...any) error {
	return fmt.Errorf("%s: %s", ev.fset.Position(n.Pos()), fmt.Sprintf(format, args...))
}

func (ev *evaluator) collectConsts(f *ast.File) {
	for _, d := range f.Decls {
		g, ok := d.(*ast.GenDecl)
		if !ok || g.Tok != token.CONST {
			continue
		}
		for _, s := range g.Specs {
			vs := s.(*ast.ValueSpec)
			for i, n := range vs.Names {
				if i < len(vs.Values) {
					if v, err := ev.eval(vs.Values[i]); err == nil {
						ev.consts[n.Name] = v
					}
				}
			}
		}
	}
}

func (ev *evaluator) rootedAtTable(c *ast.CallExpr) bool {
	for {
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		if id, ok := sel.X.(*ast.Ident); ok {
			return id.Name == ev.alias && sel.Sel.Name == "Table"
		}
		x, ok := ast.Unparen(sel.X).(*ast.CallExpr)
		if !ok {
			return false
		}
		c = x
	}
}

var schemaFuncs = map[string]reflect.Value{
	"Table":      reflect.ValueOf(schema.Table),
	"Col":        reflect.ValueOf(schema.Col),
	"Timestamps": reflect.ValueOf(schema.Timestamps),

	"SoftDeletes":       reflect.ValueOf(schema.SoftDeletes),
	"SoftDeletesColumn": reflect.ValueOf(schema.SoftDeletesColumn),
}

var schemaConsts = map[string]reflect.Value{
	"NoAction": reflect.ValueOf(schema.NoAction),
	"Cascade":  reflect.ValueOf(schema.Cascade),
	"SetNull":  reflect.ValueOf(schema.SetNull),
	"Restrict": reflect.ValueOf(schema.Restrict),
}

func (ev *evaluator) eval(e ast.Expr) (reflect.Value, error) {
	switch e := e.(type) {
	case *ast.ParenExpr:
		return ev.eval(e.X)
	case *ast.BasicLit:
		switch e.Kind {
		case token.STRING:
			s, err := strconv.Unquote(e.Value)
			if err != nil {
				return reflect.Value{}, ev.errorf(e, "bad string: %v", err)
			}
			return reflect.ValueOf(s), nil
		case token.INT:
			n, err := strconv.Atoi(e.Value)
			if err != nil {
				return reflect.Value{}, ev.errorf(e, "bad int: %v", err)
			}
			return reflect.ValueOf(n), nil
		}
	case *ast.Ident:
		if v, ok := ev.consts[e.Name]; ok {
			return v, nil
		}
		return reflect.Value{}, ev.errorf(e, "%s is not a constant declared in this file; schema files are read, not run, so use a literal or a local const", e.Name)
	case *ast.BinaryExpr:
		if e.Op == token.ADD {
			l, err := ev.eval(e.X)
			if err != nil {
				return l, err
			}
			r, err := ev.eval(e.Y)
			if err != nil {
				return r, err
			}
			if l.Kind() == reflect.String && r.Kind() == reflect.String {
				return reflect.ValueOf(l.String() + r.String()), nil
			}
		}
	case *ast.SelectorExpr:
		if id, ok := e.X.(*ast.Ident); ok && id.Name == ev.alias {
			if v, ok := schemaConsts[e.Sel.Name]; ok {
				return v, nil
			}
		}
	case *ast.CallExpr:
		return ev.call(e)
	}
	return reflect.Value{}, ev.errorf(e, "unsupported expression in a schema file")
}

func (ev *evaluator) call(c *ast.CallExpr) (reflect.Value, error) {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return reflect.Value{}, ev.errorf(c, "unsupported call in a schema file")
	}
	if c.Ellipsis.IsValid() {
		return reflect.Value{}, ev.errorf(c, "spread arguments (...) are not supported in a schema file")
	}
	var fn reflect.Value
	if id, ok := sel.X.(*ast.Ident); ok && id.Name == ev.alias {
		fn, ok = schemaFuncs[sel.Sel.Name]
		if !ok {
			return reflect.Value{}, ev.errorf(c, "%s.%s is not a schema function", ev.alias, sel.Sel.Name)
		}
	} else {
		recv, err := ev.eval(sel.X)
		if err != nil {
			return recv, err
		}
		fn = recv.MethodByName(sel.Sel.Name)
		if !fn.IsValid() {
			return reflect.Value{}, ev.errorf(sel.Sel, "%s has no method %s", recv.Type(), sel.Sel.Name)
		}
	}
	ft := fn.Type()
	args := make([]reflect.Value, len(c.Args))
	for i, a := range c.Args {
		v, err := ev.eval(a)
		if err != nil {
			return v, err
		}
		var want reflect.Type
		switch {
		case ft.IsVariadic() && i >= ft.NumIn()-1:
			want = ft.In(ft.NumIn() - 1).Elem()
		case i < ft.NumIn():
			want = ft.In(i)
		default:
			return reflect.Value{}, ev.errorf(c, "too many arguments to %s", sel.Sel.Name)
		}
		switch {
		case v.Type().AssignableTo(want):
		case v.Kind() != reflect.Interface && v.Kind() != reflect.Pointer && v.Type().ConvertibleTo(want) && v.Kind() == want.Kind():
			v = v.Convert(want)
		default:
			return reflect.Value{}, ev.errorf(a, "argument %d of %s: %s is not %s", i+1, sel.Sel.Name, v.Type(), want)
		}
		args[i] = v
	}
	need := ft.NumIn()
	if ft.IsVariadic() {
		need--
	}
	if len(args) < need {
		return reflect.Value{}, ev.errorf(c, "not enough arguments to %s", sel.Sel.Name)
	}
	out := fn.Call(args)
	if len(out) != 1 {
		return reflect.Value{}, ev.errorf(c, "%s does not return one value", sel.Sel.Name)
	}
	return out[0], nil
}

// Validate checks table and column names, types, foreign keys, and indexes.
func (s *Schema) Validate() error {
	var errs []error
	seen := map[string]string{}
	for _, t := range s.Tables {
		if prev, dup := seen[t.Name]; dup {
			errs = append(errs, fmt.Errorf("table %q is declared in both %s and %s", t.Name, prev, t.Module))
		}
		seen[t.Name] = t.Module
	}
	indexOwner := map[string]string{}
	for _, t := range s.Tables {
		if t.GoName != "" && (!token.IsIdentifier(t.GoName) || !token.IsExported(t.GoName)) {
			errs = append(errs, fmt.Errorf("table %q: GoName %q is not an exported Go identifier", t.Name, t.GoName))
		}
		for _, ix := range t.Indexes {
			if prev, dup := indexOwner[ix.Name]; dup {
				errs = append(errs, fmt.Errorf("index %q is declared on both %q and %q; index names are shared by every table", ix.Name, prev, t.Name))
			}
			indexOwner[ix.Name] = t.Name
			if ix.Name == "" || len(ix.Columns) == 0 {
				errs = append(errs, fmt.Errorf("index %q on %q needs a name and at least one column", ix.Name, t.Name))
			}
			if (ix.Opclass != "" && ix.Method == "") || !sqlWord(ix.Method) || !sqlWord(ix.Opclass) {
				errs = append(errs, fmt.Errorf("index %q on %q: method %q and opclass %q must be plain SQL names, and an opclass needs a method", ix.Name, t.Name, ix.Method, ix.Opclass))
			}
		}
	}
	for _, t := range s.Tables {
		cols := map[string]bool{}
		pks := 0
		for _, c := range t.Columns {
			if cols[c.Name] {
				errs = append(errs, fmt.Errorf("table %q declares column %q twice", t.Name, c.Name))
			}
			cols[c.Name] = true
			if c.Type.Kind == "" {
				errs = append(errs, fmt.Errorf("column %s.%s has no type", t.Name, c.Name))
			}
			if c.Type.Kind == schema.KindVector && c.Type.VectorDim < 1 {
				errs = append(errs, fmt.Errorf("column %s.%s: Vector needs a dimension of at least 1", t.Name, c.Name))
			}
			if c.PrimaryKey {
				pks++
			}
			if r := c.References; r != nil {
				target, ok := s.Table(r.Table)
				if !ok {
					errs = append(errs, fmt.Errorf("column %s.%s references unknown table %q", t.Name, c.Name, r.Table))
					continue
				}
				if _, ok := target.Column(r.Column); !ok || r.Column == "" {
					errs = append(errs, fmt.Errorf("column %s.%s references unknown column %s.%s", t.Name, c.Name, r.Table, r.Column))
				}
			}
		}
		if pks > 1 {
			errs = append(errs, fmt.Errorf("table %q has %d primary key columns; composite keys are not supported, use Unique", t.Name, pks))
		}
		for _, ix := range t.Indexes {
			for _, c := range ix.Columns {
				if !cols[c] {
					errs = append(errs, fmt.Errorf("index %q on %q uses unknown column %q", ix.Name, t.Name, c))
				}
			}
		}
	}
	return errors.Join(errs...)
}

// sqlWord reports whether s is empty or a lower-case SQL name such as hnsw
// or vector_cosine_ops.
func sqlWord(s string) bool {
	for i, r := range s {
		if !(r == '_' || r >= 'a' && r <= 'z' || i > 0 && r >= '0' && r <= '9') {
			return false
		}
	}
	return true
}

// SortTables orders tables so that every table comes after the tables it
// references (self-references aside), breaking ties by name. It fails on a
// foreign key cycle and names the tables in it.
func SortTables(tables []schema.TableSpec) ([]schema.TableSpec, error) {
	byName := map[string]schema.TableSpec{}
	deps := map[string]map[string]bool{}
	for _, t := range tables {
		byName[t.Name] = t
		deps[t.Name] = map[string]bool{}
	}
	for _, t := range tables {
		for _, c := range t.Columns {
			if r := c.References; r != nil && r.Table != t.Name {
				if _, ok := byName[r.Table]; ok {
					deps[t.Name][r.Table] = true
				}
			}
		}
	}
	var out []schema.TableSpec
	done := map[string]bool{}
	for len(out) < len(tables) {
		var ready []string
		for name, ds := range deps {
			if done[name] {
				continue
			}
			ok := true
			for d := range ds {
				if !done[d] {
					ok = false
					break
				}
			}
			if ok {
				ready = append(ready, name)
			}
		}
		if len(ready) == 0 {
			var stuck []string
			for name := range deps {
				if !done[name] {
					stuck = append(stuck, name)
				}
			}
			slices.Sort(stuck)
			return nil, fmt.Errorf("%w among tables %s", ErrFKCycle, strings.Join(stuck, ", "))
		}
		slices.Sort(ready)
		for _, name := range ready {
			done[name] = true
			out = append(out, byName[name])
		}
	}
	return out, nil
}

// ErrFKCycle is returned by SortTables when foreign keys form a cycle.
var ErrFKCycle = errors.New("diff: foreign key cycle")
