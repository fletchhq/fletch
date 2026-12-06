package runner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

const openapiFile = "openapi.json"

// openapiDoc is the OpenAPI 3.1 document. Maps keep the output sorted, so
// the same routes always produce the same bytes.
type openapiDoc struct {
	OpenAPI    string                    `json:"openapi"`
	Info       map[string]string         `json:"info"`
	Paths      map[string]map[string]any `json:"paths"`
	Components map[string]any            `json:"components"`
}

type openapiOptions struct {
	Title   string
	Version string
}

// buildOpenAPI reads the Go packages under root and describes their routes
// as OpenAPI 3.1. Nothing is compiled or run: routes are the calls to
// Handle, Get, Post, Put, Patch, Delete, and the typed router functions
// (GetJSON, PostForm, and the rest) found in the syntax, and their input
// and output types are read from the struct declarations.
func buildOpenAPI(root string, o openapiOptions) ([]byte, error) {
	a, err := loadOpenAPIProject(root)
	if err != nil {
		return nil, err
	}
	if o.Title == "" {
		o.Title = path.Base(a.module)
		if o.Title == "." || o.Title == "" {
			o.Title = filepath.Base(root)
		}
	}
	if o.Version == "" {
		o.Version = "0.1.0"
	}
	doc := openapiDoc{
		OpenAPI: "3.1.0",
		Info:    map[string]string{"title": o.Title, "version": o.Version},
		Paths:   map[string]map[string]any{},
	}
	usedOpIDs := map[string]int{}
	for _, r := range a.routes() {
		item := doc.Paths[r.path]
		if item == nil {
			item = map[string]any{}
			doc.Paths[r.path] = item
		}
		op := a.operation(r)
		op["operationId"] = uniqueOperationID(usedOpIDs, op["operationId"].(string))
		item[strings.ToLower(r.method)] = op
	}
	schemas := map[string]any{"Problem": problemSchema()}
	for k, v := range a.components {
		schemas[k] = v
	}
	doc.Components = map[string]any{"schemas": schemas}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func problemSchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "RFC 9457 problem details",
		"properties": map[string]any{
			"type":     map[string]any{"type": "string", "format": "uri-reference"},
			"title":    map[string]any{"type": "string"},
			"status":   map[string]any{"type": "integer"},
			"detail":   map[string]any{"type": "string"},
			"instance": map[string]any{"type": "string", "format": "uri-reference"},
		},
		"additionalProperties": true,
	}
}

type oaRoute struct {
	method, path, name, kind string
	in, out                  ast.Expr
	file                     *oaFile
}

type oaFile struct {
	dir     string
	imports map[string]string
}

type oaType struct {
	file *oaFile
	name string
	expr ast.Expr
}

type oaProject struct {
	module     string
	root       string
	types      map[string]*oaType
	funcs      map[string]*ast.FuncDecl
	methods    map[string]*ast.FuncDecl
	funcFile   map[*ast.FuncDecl]*oaFile
	found      []oaRoute
	components map[string]any
	names      map[string]string
	building   map[string]bool
}

func loadOpenAPIProject(root string) (*oaProject, error) {
	a := &oaProject{
		root: root, types: map[string]*oaType{}, funcs: map[string]*ast.FuncDecl{}, methods: map[string]*ast.FuncDecl{},
		funcFile: map[*ast.FuncDecl]*oaFile{}, components: map[string]any{}, names: map[string]string{}, building: map[string]bool{},
	}
	if b, err := os.ReadFile(filepath.Join(root, "go.mod")); err == nil {
		for line := range strings.Lines(string(b)) {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
				a.module = strings.Trim(strings.TrimSpace(rest), `"`)
				break
			}
		}
	}
	type parsed struct {
		file *oaFile
		ast  *ast.File
	}
	var files []parsed
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if p != root && (strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_") || n == "node_modules" || n == "vendor" || n == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(p))
		of := &oaFile{dir: filepath.ToSlash(rel), imports: map[string]string{}}
		for _, imp := range f.Imports {
			ip, _ := strconv.Unquote(imp.Path.Value)
			name := path.Base(ip)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			of.imports[name] = ip
		}
		files = append(files, parsed{of, f})
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, pf := range files {
		for _, decl := range pf.ast.Decls {
			switch d := decl.(type) {
			case *ast.GenDecl:
				for _, sp := range d.Specs {
					if ts, ok := sp.(*ast.TypeSpec); ok {
						a.types[pf.file.dir+"."+ts.Name.Name] = &oaType{file: pf.file, name: ts.Name.Name, expr: ts.Type}
					}
				}
			case *ast.FuncDecl:
				a.funcFile[d] = pf.file
				if d.Recv == nil {
					a.funcs[pf.file.dir+"."+d.Name.Name] = d
				} else {
					a.methods[pf.file.dir+"."+d.Name.Name] = d
				}
			}
		}
	}
	for _, pf := range files {
		a.scanRoutes(pf.file, pf.ast)
	}
	return a, nil
}

var oaTypedRoutes = map[string]struct{ method, kind string }{
	"GetJSON": {"GET", "json"}, "PostJSON": {"POST", "json"}, "PutJSON": {"PUT", "json"}, "PatchJSON": {"PATCH", "json"}, "DeleteJSON": {"DELETE", "json"},
	"GetText": {"GET", "text"}, "PostText": {"POST", "text"},
	"GetHTML": {"GET", "html"},
	"GetPage": {"GET", "page"}, "PostForm": {"POST", "page"}, "PutForm": {"PUT", "page"}, "PatchForm": {"PATCH", "page"}, "DeleteForm": {"DELETE", "page"},
}

var methodNames = map[string]string{"Get": "GET", "Post": "POST", "Put": "PUT", "Patch": "PATCH", "Delete": "DELETE"}

var httpMethodConsts = map[string]string{
	"MethodGet": "GET", "MethodPost": "POST", "MethodPut": "PUT", "MethodPatch": "PATCH", "MethodDelete": "DELETE",
}

func strLit(e ast.Expr) (string, bool) {
	bl, ok := e.(*ast.BasicLit)
	if !ok || bl.Kind != token.STRING {
		return "", false
	}
	s, err := strconv.Unquote(bl.Value)
	return s, err == nil
}

func (a *oaProject) scanRoutes(of *oaFile, f *ast.File) {
	prefix := map[string]string{}
	base := func(e ast.Expr) string {
		if id, ok := e.(*ast.Ident); ok {
			return prefix[id.Name]
		}
		return ""
	}
	groupOf := func(e ast.Expr) (string, bool) {
		c, ok := e.(*ast.CallExpr)
		if !ok {
			return "", false
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Group" || len(c.Args) < 1 {
			return "", false
		}
		p, ok := strLit(c.Args[0])
		if !ok {
			return "", false
		}
		return base(sel.X) + p, true
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Lhs) == len(x.Rhs) {
				for i := range x.Lhs {
					if id, ok := x.Lhs[i].(*ast.Ident); ok {
						if p, ok := groupOf(x.Rhs[i]); ok {
							prefix[id.Name] = p
						}
					}
				}
			}
		case *ast.CallExpr:
			a.scanCall(of, x, base)
		}
		return true
	})
}

func (a *oaProject) scanCall(of *oaFile, c *ast.CallExpr, base func(ast.Expr) string) {
	fun := c.Fun
	var targs []ast.Expr
	switch x := fun.(type) {
	case *ast.IndexExpr:
		fun, targs = x.X, []ast.Expr{x.Index}
	case *ast.IndexListExpr:
		fun, targs = x.X, x.Indices
	}
	var name string
	switch x := fun.(type) {
	case *ast.SelectorExpr:
		name = x.Sel.Name
	case *ast.Ident:
		name = x.Name
	default:
		return
	}
	if t, ok := oaTypedRoutes[name]; ok && len(c.Args) >= 4 {
		pat, ok := strLit(c.Args[2])
		if !ok {
			return
		}
		r := oaRoute{method: t.method, path: openapiPath(base(c.Args[0]) + pat), kind: t.kind, file: of}
		r.name, _ = strLit(c.Args[1])
		if len(targs) > 0 {
			r.in = targs[0]
			if len(targs) > 1 && t.kind == "json" {
				r.out = targs[1]
			}
		}
		if r.in == nil || (t.kind == "json" && r.out == nil) {
			in, out := a.handlerTypes(of, c.Args[3])
			if r.in == nil {
				r.in = in
			}
			if r.out == nil && t.kind == "json" {
				r.out = out
			}
		}
		a.found = append(a.found, r)
		return
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return
	}
	if name == "Handle" && len(c.Args) >= 2 {
		var method string
		switch m := c.Args[0].(type) {
		case *ast.SelectorExpr:
			method = httpMethodConsts[m.Sel.Name]
		case *ast.BasicLit:
			if s, ok := strLit(m); ok {
				method = strings.ToUpper(s)
			}
		}
		pat, ok := strLit(c.Args[1])
		if method == "" || !ok {
			return
		}
		a.found = append(a.found, oaRoute{method: method, path: openapiPath(base(sel.X) + pat), kind: "handler", file: of, name: routeNameOption(c.Args[2:])})
		return
	}
	if m, ok := methodNames[name]; ok && len(c.Args) >= 2 {
		if pat, ok := strLit(c.Args[0]); ok && strings.HasPrefix(pat, "/") {
			a.found = append(a.found, oaRoute{method: m, path: openapiPath(base(sel.X) + pat), kind: "handler", file: of, name: routeNameOption(c.Args[1:])})
		}
	}
}

// routeNameOption finds a WithName("...") route option among args.
func routeNameOption(args []ast.Expr) string {
	for _, arg := range args {
		c, ok := arg.(*ast.CallExpr)
		if !ok || len(c.Args) != 1 {
			continue
		}
		var fn string
		switch f := c.Fun.(type) {
		case *ast.SelectorExpr:
			fn = f.Sel.Name
		case *ast.Ident:
			fn = f.Name
		}
		if fn == "WithName" {
			if name, ok := strLit(c.Args[0]); ok {
				return name
			}
		}
	}
	return ""
}

// uniqueOperationID returns id, or id2, id3... when an earlier operation
// already took it. OpenAPI requires operationId to be unique in a document.
func uniqueOperationID(used map[string]int, id string) string {
	used[id]++
	if used[id] == 1 {
		return id
	}
	for n := used[id]; ; n++ {
		cand := id + strconv.Itoa(n)
		if used[cand] == 0 {
			used[cand] = 1
			return cand
		}
	}
}

// openapiPath turns a Go 1.22 route pattern into an OpenAPI path: {id} stays,
// {rest...} becomes {rest}, and a trailing {$} is dropped.
func openapiPath(p string) string {
	p = strings.ReplaceAll(p, "{$}", "")
	for {
		i := strings.Index(p, "...}")
		if i < 0 {
			break
		}
		p = p[:i] + p[i+3:]
	}
	if p == "" {
		return "/"
	}
	return p
}

// handlerTypes reads In and Out from the signature of a typed route's
// handler: func(*router.Ctx, *In) (Out, error).
func (a *oaProject) handlerTypes(of *oaFile, h ast.Expr) (in, out ast.Expr) {
	var ft *ast.FuncType
	switch x := h.(type) {
	case *ast.FuncLit:
		ft = x.Type
	case *ast.Ident:
		if d := a.funcs[of.dir+"."+x.Name]; d != nil {
			ft = d.Type
		}
	case *ast.SelectorExpr:
		if d := a.methods[of.dir+"."+x.Sel.Name]; d != nil {
			ft = d.Type
		}
	}
	if ft == nil {
		return nil, nil
	}
	var params []ast.Expr
	for _, f := range ft.Params.List {
		n := max(len(f.Names), 1)
		for range n {
			params = append(params, f.Type)
		}
	}
	if len(params) >= 2 {
		if s, ok := params[1].(*ast.StarExpr); ok {
			in = s.X
		}
	}
	if ft.Results != nil && len(ft.Results.List) > 0 {
		out = ft.Results.List[0].Type
	}
	return in, out
}

func (a *oaProject) routes() []oaRoute {
	seen := map[string]bool{}
	var out []oaRoute
	for _, r := range a.found {
		k := r.method + " " + r.path
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].path != out[j].path {
			return out[i].path < out[j].path
		}
		return out[i].method < out[j].method
	})
	return out
}

func templateParams(p string) []string {
	var out []string
	for {
		i := strings.Index(p, "{")
		if i < 0 {
			return out
		}
		j := strings.Index(p[i:], "}")
		if j < 0 {
			return out
		}
		out = append(out, p[i+1:i+j])
		p = p[i+j+1:]
	}
}

func (a *oaProject) operation(r oaRoute) map[string]any {
	op := map[string]any{}
	if r.name != "" {
		op["operationId"] = r.name
	} else {
		op["operationId"] = strings.ToLower(r.method) + operationSuffix(r.path)
	}
	var params []any
	fields := a.inputFields(r)
	pathTypes := map[string]any{}
	for _, f := range fields {
		if f.where == "path" {
			pathTypes[f.name] = f.schema
		}
	}
	for _, name := range templateParams(r.path) {
		s, ok := pathTypes[name]
		if !ok {
			s = map[string]any{"type": "string"}
		}
		params = append(params, map[string]any{"name": name, "in": "path", "required": true, "schema": s})
	}
	var jsonProps, formProps []oaField
	for _, f := range fields {
		switch f.where {
		case "query":
			p := map[string]any{"name": f.name, "in": "query", "schema": f.schema}
			if f.required {
				p["required"] = true
			}
			params = append(params, p)
		case "json":
			jsonProps = append(jsonProps, f)
		case "form":
			formProps = append(formProps, f)
		}
	}
	if len(params) > 0 {
		op["parameters"] = params
	}
	if r.method == "POST" || r.method == "PUT" || r.method == "PATCH" {
		content := map[string]any{}
		if len(jsonProps) > 0 {
			content["application/json"] = map[string]any{"schema": objectSchema(jsonProps)}
		}
		if len(formProps) > 0 {
			content["application/x-www-form-urlencoded"] = map[string]any{"schema": objectSchema(formProps)}
		}
		if len(content) > 0 {
			op["requestBody"] = map[string]any{"required": true, "content": content}
		}
	}
	problem := map[string]any{"description": "Problem details", "content": map[string]any{"application/problem+json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Problem"}}}}
	resp := map[string]any{}
	switch r.kind {
	case "json":
		ok := map[string]any{"description": "OK"}
		if r.out != nil {
			ok["content"] = map[string]any{"application/json": map[string]any{"schema": a.schemaFor(r.file, r.out)}}
		}
		resp["200"] = ok
	case "text":
		resp["200"] = map[string]any{"description": "OK", "content": map[string]any{"text/plain": map[string]any{"schema": map[string]any{"type": "string"}}}}
	case "html":
		resp["200"] = map[string]any{"description": "OK", "content": map[string]any{"text/html": map[string]any{"schema": map[string]any{"type": "string"}}}}
	case "page":
		resp["200"] = map[string]any{"description": "OK", "content": map[string]any{"text/html": map[string]any{"schema": map[string]any{"type": "string"}}}}
		resp["303"] = map[string]any{"description": "See Other"}
	default:
		resp["200"] = map[string]any{"description": "OK"}
	}
	if len(params) > 0 || len(fields) > 0 {
		resp["400"] = problem
	}
	resp["default"] = problem
	op["responses"] = resp
	return op
}

func operationSuffix(p string) string {
	var b strings.Builder
	for _, seg := range strings.Split(p, "/") {
		seg = strings.Trim(seg, "{}")
		if seg == "" {
			continue
		}
		b.WriteString(strings.ToUpper(seg[:1]) + seg[1:])
	}
	if b.Len() == 0 {
		return "Root"
	}
	return b.String()
}

type oaField struct {
	name, where string
	schema      map[string]any
	required    bool
}

func objectSchema(fs []oaField) map[string]any {
	props := map[string]any{}
	var req []string
	for _, f := range fs {
		props[f.name] = f.schema
		if f.required {
			req = append(req, f.name)
		}
	}
	s := map[string]any{"type": "object", "properties": props}
	if len(req) > 0 {
		sort.Strings(req)
		s["required"] = req
	}
	return s
}

// inputFields lists the fields of a route's input struct by where they bind
// from: path, query, form, or json.
func (a *oaProject) inputFields(r oaRoute) []oaField {
	if r.in == nil {
		return nil
	}
	st, of := a.structOf(r.file, r.in)
	if st == nil {
		return nil
	}
	return a.collectFields(of, st, func(tag reflect.StructTag, goName string) (string, string, bool) {
		for _, w := range []string{"path", "query", "form"} {
			if v, ok := tag.Lookup(w); ok {
				n, _, _ := strings.Cut(v, ",")
				if n != "" && n != "-" {
					return w, n, true
				}
			}
		}
		if v, ok := tag.Lookup("json"); ok {
			n, _, _ := strings.Cut(v, ",")
			if n == "-" {
				return "", "", false
			}
			if n == "" {
				n = goName
			}
			return "json", n, true
		}
		return "", "", false
	})
}

func (a *oaProject) collectFields(of *oaFile, st *ast.StructType, bind func(reflect.StructTag, string) (string, string, bool)) []oaField {
	var out []oaField
	for _, f := range st.Fields.List {
		var tag reflect.StructTag
		if f.Tag != nil {
			s, _ := strconv.Unquote(f.Tag.Value)
			tag = reflect.StructTag(s)
		}
		if len(f.Names) == 0 {
			if inner, iof := a.structOf(of, f.Type); inner != nil {
				out = append(out, a.collectFields(iof, inner, bind)...)
			}
			continue
		}
		for _, n := range f.Names {
			if !n.IsExported() {
				continue
			}
			where, name, ok := bind(tag, n.Name)
			if !ok {
				continue
			}
			s := a.schemaFor(of, f.Type)
			_, ptr := f.Type.(*ast.StarExpr)
			required := !ptr
			if jt, ok := tag.Lookup("json"); ok && strings.Contains(jt, "omitempty") {
				required = false
			}
			if where == "path" {
				required = true
			}
			if v, ok := tag.Lookup("validate"); ok {
				s = applyValidate(s, v)
				required = strings.Contains(","+v+",", ",required,") || where == "path"
			} else if where != "path" && where != "json" {
				required = false
			}
			out = append(out, oaField{name: name, where: where, schema: s, required: required})
		}
	}
	return out
}

func applyValidate(s map[string]any, tag string) map[string]any {
	out := map[string]any{}
	for k, v := range s {
		out[k] = v
	}
	if _, ref := out["$ref"]; ref {
		return out
	}
	typ, _ := out["type"].(string)
	for _, part := range strings.Split(tag, ",") {
		name, arg, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch name {
		case "min", "max":
			n, err := strconv.ParseFloat(arg, 64)
			if err != nil {
				continue
			}
			switch typ {
			case "string":
				out[map[string]string{"min": "minLength", "max": "maxLength"}[name]] = int(n)
			case "array":
				out[map[string]string{"min": "minItems", "max": "maxItems"}[name]] = int(n)
			case "integer", "number":
				out[map[string]string{"min": "minimum", "max": "maximum"}[name]] = n
			}
		case "oneof":
			var vals []any
			for _, f := range strings.Fields(arg) {
				if typ == "integer" || typ == "number" {
					if n, err := strconv.ParseFloat(f, 64); err == nil {
						vals = append(vals, n)
					}
					continue
				}
				vals = append(vals, f)
			}
			if len(vals) > 0 {
				out["enum"] = vals
			}
		}
	}
	return out
}

// structOf resolves e to a struct declaration, following named types in the
// project.
func (a *oaProject) structOf(of *oaFile, e ast.Expr) (*ast.StructType, *oaFile) {
	for range 8 {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.StructType:
			return x, of
		case *ast.Ident:
			t := a.types[of.dir+"."+x.Name]
			if t == nil {
				return nil, nil
			}
			e, of = t.expr, t.file
		case *ast.SelectorExpr:
			t, _ := a.lookupSelector(of, x)
			if t == nil {
				return nil, nil
			}
			e, of = t.expr, t.file
		default:
			return nil, nil
		}
	}
	return nil, nil
}

func (a *oaProject) lookupSelector(of *oaFile, x *ast.SelectorExpr) (*oaType, string) {
	id, ok := x.X.(*ast.Ident)
	if !ok {
		return nil, ""
	}
	ip := of.imports[id.Name]
	if a.module == "" || (ip != a.module && !strings.HasPrefix(ip, a.module+"/")) {
		return nil, ip
	}
	dir := strings.TrimPrefix(strings.TrimPrefix(ip, a.module), "/")
	if dir == "" {
		dir = "."
	}
	return a.types[dir+"."+x.Sel.Name], ip
}

// schemaFor describes the Go type expression e as a JSON schema, adding
// named structs to components.schemas.
func (a *oaProject) schemaFor(of *oaFile, e ast.Expr) map[string]any {
	switch x := e.(type) {
	case nil:
		return map[string]any{}
	case *ast.StarExpr:
		return nullable(a.schemaFor(of, x.X))
	case *ast.ParenExpr:
		return a.schemaFor(of, x.X)
	case *ast.ArrayType:
		if id, ok := x.Elt.(*ast.Ident); ok && id.Name == "byte" && x.Len == nil {
			return map[string]any{"type": "string", "contentEncoding": "base64"}
		}
		return map[string]any{"type": "array", "items": a.schemaFor(of, x.Elt)}
	case *ast.MapType:
		return map[string]any{"type": "object", "additionalProperties": a.schemaFor(of, x.Value)}
	case *ast.InterfaceType:
		return map[string]any{}
	case *ast.StructType:
		return a.structSchema(of, x)
	case *ast.Ident:
		if s, ok := scalarSchema(x.Name); ok {
			return s
		}
		t := a.types[of.dir+"."+x.Name]
		if t == nil {
			return map[string]any{}
		}
		return a.namedSchema(t)
	case *ast.SelectorExpr:
		if id, ok := x.X.(*ast.Ident); ok && of.imports[id.Name] == "time" {
			switch x.Sel.Name {
			case "Time":
				return map[string]any{"type": "string", "format": "date-time"}
			case "Duration":
				return map[string]any{"type": "integer", "format": "int64"}
			}
		}
		if t, _ := a.lookupSelector(of, x); t != nil {
			return a.namedSchema(t)
		}
		return map[string]any{}
	}
	return map[string]any{}
}

func scalarSchema(name string) (map[string]any, bool) {
	switch name {
	case "string":
		return map[string]any{"type": "string"}, true
	case "bool":
		return map[string]any{"type": "boolean"}, true
	case "int", "int64":
		return map[string]any{"type": "integer", "format": "int64"}, true
	case "int8", "int16", "int32", "rune":
		return map[string]any{"type": "integer", "format": "int32"}, true
	case "uint", "uint8", "uint16", "uint32", "uint64", "byte":
		return map[string]any{"type": "integer", "minimum": 0}, true
	case "float32":
		return map[string]any{"type": "number", "format": "float"}, true
	case "float64":
		return map[string]any{"type": "number", "format": "double"}, true
	case "any", "error":
		return map[string]any{}, true
	}
	return nil, false
}

func nullable(s map[string]any) map[string]any {
	if _, ref := s["$ref"]; ref {
		return map[string]any{"anyOf": []any{s, map[string]any{"type": "null"}}}
	}
	out := map[string]any{}
	for k, v := range s {
		out[k] = v
	}
	if t, ok := out["type"].(string); ok {
		out["type"] = []any{t, "null"}
	}
	return out
}

func (a *oaProject) namedSchema(t *oaType) map[string]any {
	if _, ok := t.expr.(*ast.StructType); !ok {
		return a.schemaFor(t.file, t.expr)
	}
	key := t.file.dir + "." + t.name
	name, ok := a.names[key]
	if !ok {
		name = t.name
		for _, taken := range a.names {
			if taken == name {
				name = path.Base(t.file.dir) + "." + t.name
				break
			}
		}
		if t.file.dir == "." && name != t.name {
			name = "root." + t.name
		}
		a.names[key] = name
	}
	if _, done := a.components[name]; !done && !a.building[key] {
		a.building[key] = true
		a.components[name] = a.structSchema(t.file, t.expr.(*ast.StructType))
		delete(a.building, key)
	}
	return map[string]any{"$ref": "#/components/schemas/" + name}
}

func (a *oaProject) structSchema(of *oaFile, st *ast.StructType) map[string]any {
	fields := a.collectFields(of, st, func(tag reflect.StructTag, goName string) (string, string, bool) {
		n := goName
		if v, ok := tag.Lookup("json"); ok {
			jn, _, _ := strings.Cut(v, ",")
			if jn == "-" {
				return "", "", false
			}
			if jn != "" {
				n = jn
			}
		}
		return "json", n, true
	})
	s := objectSchema(fields)
	if _, ok := s["properties"].(map[string]any); ok && len(fields) == 0 {
		delete(s, "properties")
	}
	return s
}

func genOpenAPICmd(args []string, stdout, stderr io.Writer) int {
	fl := newFlags("gen openapi", stderr)
	out := fl.String("out", openapiFile, "file to write; - for stdout")
	title := fl.String("title", "", "info.title (default: the module's last element)")
	version := fl.String("version", "", "info.version (default 0.1.0)")
	if err := fl.Parse(interspersed(args)); err != nil || fl.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: fletch gen openapi [--out openapi.json] [--title <t>] [--version <v>]")
		return 2
	}
	b, err := buildOpenAPI(".", openapiOptions{Title: *title, Version: *version})
	if err != nil {
		fmt.Fprintln(stderr, "fletch gen openapi:", err)
		return 1
	}
	if *out == "-" {
		stdout.Write(b)
		return 0
	}
	if old, err := os.ReadFile(*out); err == nil && bytes.Equal(old, b) {
		fmt.Fprintln(stdout, *out, "is up to date")
		return 0
	}
	if err := os.WriteFile(*out, b, 0o644); err != nil {
		fmt.Fprintln(stderr, "fletch gen openapi:", err)
		return 1
	}
	fmt.Fprintln(stdout, "wrote", *out)
	return 0
}

func openapiInfoOf(b []byte, key string) string {
	var doc struct {
		Info map[string]string `json:"info"`
	}
	if json.Unmarshal(b, &doc) != nil {
		return ""
	}
	return doc.Info[key]
}

func openapiTitleOf(b []byte) string   { return openapiInfoOf(b, "title") }
func openapiVersionOf(b []byte) string { return openapiInfoOf(b, "version") }
