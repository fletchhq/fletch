package main

import (
	"bytes"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/nock/diff"
)

// Diagnostic codes of the modular layout checks.
const (
	codeModuleBoundary = "W0510"
	codeTableOwnership = "W0511"
	codeUnmounted      = "W0512"
	codeSchemaDrift    = "W0513"
	codeOpenAPIStale   = "W0514"
	codeSchemaInvalid  = "W0515"
	codeCardField      = "W0314"
)

// moduleInfo is one directory under modules/.
type moduleInfo struct {
	Name    string
	Dir     string
	HasFile bool
	Tables  []string
	// Private are the exported names of schema.go, schema_gen.go, and
	// store.go: the module's table descriptors and data access, which no
	// other module may use.
	Private map[string]bool
}

// listModules reads modules/*/ under root: every directory with a module.go.
func listModules(root string) ([]moduleInfo, error) {
	entries, err := os.ReadDir(filepath.Join(root, "modules"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []moduleInfo
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		dir := filepath.Join(root, "modules", e.Name())
		m := moduleInfo{Name: e.Name(), Dir: "modules/" + e.Name(), Private: map[string]bool{}}
		if _, err := os.Stat(filepath.Join(dir, "module.go")); err != nil {
			continue
		}
		m.HasFile = true
		fset := token.NewFileSet()
		for _, f := range []string{"schema.go", "schema_gen.go", "store.go"} {
			af, err := parser.ParseFile(fset, filepath.Join(dir, f), nil, parser.SkipObjectResolution)
			if err != nil {
				continue
			}
			for _, d := range af.Decls {
				switch d := d.(type) {
				case *goast.GenDecl:
					for _, sp := range d.Specs {
						switch sp := sp.(type) {
						case *goast.TypeSpec:
							m.Private[sp.Name.Name] = true
						case *goast.ValueSpec:
							for _, n := range sp.Names {
								m.Private[n.Name] = true
							}
						}
					}
				case *goast.FuncDecl:
					if d.Recv == nil {
						m.Private[d.Name.Name] = true
					}
				}
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// checkModules enforces the modular layout: module boundaries, table
// ownership, and that every module is mounted by bootstrap.
func checkModules(root string) []ax.Diagnostic {
	mods, err := listModules(root)
	if err != nil || len(mods) == 0 {
		return nil
	}
	modPath, _ := moduleOf(root)
	owner := map[string]string{}
	if s, err := diff.ParseProject(root); err == nil {
		for _, t := range s.Tables {
			owner[t.Name] = t.Module
		}
	}
	var diags []ax.Diagnostic
	diags = append(diags, checkUnmounted(root, modPath, mods)...)
	byName := map[string]moduleInfo{}
	for _, m := range mods {
		byName[m.Name] = m
	}
	for _, m := range mods {
		diags = append(diags, checkModuleSources(root, modPath, m, byName, owner)...)
	}
	return diags
}

func moduleOf(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(b)) {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			return strings.Trim(strings.TrimSpace(rest), `"`), nil
		}
	}
	return "", fmt.Errorf("go.mod has no module directive")
}

// bootstrapExpr is an expression in a bootstrap file, with the file's
// import names (local name to module name) to read it by.
type bootstrapExpr struct {
	expr    goast.Expr
	imports map[string]string
}

// mountedModules is the set of modules that bootstrap passes to a Mount
// call. An argument counts when it refers to the module's package, directly
// (listings.New(db)) or through a variable whose value does (m :=
// listings.New(db); app.Mount(m), or a slice spread with mods...). Importing
// the package is not enough.
func mountedModules(root, modPath string) map[string]bool {
	files, _ := filepath.Glob(filepath.Join(root, "bootstrap", "*.go"))
	fset := token.NewFileSet()
	vars := map[string][]bootstrapExpr{}
	var args []bootstrapExpr
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		imports := map[string]string{}
		for _, imp := range af.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			rest, ok := strings.CutPrefix(p, modPath+"/modules/")
			if !ok || strings.Contains(rest, "/") {
				continue
			}
			name := rest
			if imp.Name != nil {
				name = imp.Name.Name
			}
			if name != "_" && name != "." {
				imports[name] = rest
			}
		}
		goast.Inspect(af, func(n goast.Node) bool {
			switch n := n.(type) {
			case *goast.AssignStmt:
				for i, l := range n.Lhs {
					id, ok := l.(*goast.Ident)
					switch {
					case !ok:
					case len(n.Lhs) == len(n.Rhs):
						vars[id.Name] = append(vars[id.Name], bootstrapExpr{n.Rhs[i], imports})
					case len(n.Rhs) == 1 && i == 0:
						vars[id.Name] = append(vars[id.Name], bootstrapExpr{n.Rhs[0], imports})
					}
				}
			case *goast.ValueSpec:
				if len(n.Names) == len(n.Values) {
					for i, id := range n.Names {
						vars[id.Name] = append(vars[id.Name], bootstrapExpr{n.Values[i], imports})
					}
				}
			case *goast.CallExpr:
				var fn string
				switch f := n.Fun.(type) {
				case *goast.SelectorExpr:
					fn = f.Sel.Name
				case *goast.Ident:
					fn = f.Name
				}
				if fn == "Mount" {
					for _, a := range n.Args {
						args = append(args, bootstrapExpr{a, imports})
					}
				}
				if fn == "append" && len(n.Args) > 1 {
					if id, ok := n.Args[0].(*goast.Ident); ok {
						for _, a := range n.Args[1:] {
							vars[id.Name] = append(vars[id.Name], bootstrapExpr{a, imports})
						}
					}
				}
			}
			return true
		})
	}
	mounted := map[string]bool{}
	seen := map[string]bool{}
	var walk func(e bootstrapExpr)
	walk = func(e bootstrapExpr) {
		goast.Inspect(e.expr, func(n goast.Node) bool {
			switch n := n.(type) {
			case *goast.SelectorExpr:
				if id, ok := n.X.(*goast.Ident); ok {
					if mod, ok := e.imports[id.Name]; ok {
						mounted[mod] = true
						return false
					}
				}
				walk(bootstrapExpr{n.X, e.imports})
				return false
			case *goast.Ident:
				if !seen[n.Name] {
					seen[n.Name] = true
					for _, v := range vars[n.Name] {
						walk(v)
					}
				}
			}
			return true
		})
	}
	for _, a := range args {
		walk(a)
	}
	return mounted
}

func checkUnmounted(root, modPath string, mods []moduleInfo) []ax.Diagnostic {
	mounted := mountedModules(root, modPath)
	var diags []ax.Diagnostic
	for _, m := range mods {
		if !mounted[m.Name] {
			diags = append(diags, diag(codeUnmounted, ax.SeverityWarning, m.Dir+"/module.go", 1, 1,
				fmt.Sprintf("module %q is never mounted: no Mount(...) call in bootstrap passes %s/%s", m.Name, modPath, m.Dir),
				"import it in bootstrap/app.go and pass it to app.Mount(...)"))
		}
	}
	return diags
}

func checkModuleSources(root, modPath string, m moduleInfo, byName map[string]moduleInfo, owner map[string]string) []ax.Diagnostic {
	var diags []ax.Diagnostic
	dir := filepath.Join(root, filepath.FromSlash(m.Dir))
	fset := token.NewFileSet()
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		base := d.Name()
		switch {
		case strings.HasSuffix(base, ".sql"):
			diags = append(diags, tableRefs(rel, m, string(mustRead(p)), owner)...)
		case strings.HasSuffix(base, ".go") && !strings.HasSuffix(base, "_test.go"):
			af, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
			if err != nil {
				return nil
			}
			diags = append(diags, importBoundary(fset, af, rel, modPath, m, byName)...)
			if base != "schema.go" && base != "schema_gen.go" {
				goast.Inspect(af, func(n goast.Node) bool {
					lit, ok := n.(*goast.BasicLit)
					if !ok || lit.Kind != token.STRING {
						return true
					}
					s, err := strconv.Unquote(lit.Value)
					if err != nil {
						return true
					}
					pos := fset.Position(lit.Pos())
					for _, d := range tableRefs(rel, m, s, owner) {
						d.Line, d.Col = pos.Line, pos.Column
						diags = append(diags, d)
					}
					return true
				})
			}
		}
		return nil
	})
	return diags
}

func mustRead(p string) []byte {
	b, _ := os.ReadFile(p)
	return b
}

// importBoundary reports imports of another module's subpackages (its views
// and the like) and uses of its table descriptors.
func importBoundary(fset *token.FileSet, af *goast.File, rel, modPath string, m moduleInfo, byName map[string]moduleInfo) []ax.Diagnostic {
	var diags []ax.Diagnostic
	names := map[string]moduleInfo{}
	for _, imp := range af.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		rest, ok := strings.CutPrefix(p, modPath+"/modules/")
		if !ok {
			continue
		}
		parts := strings.Split(rest, "/")
		other, ok := byName[parts[0]]
		if !ok || other.Name == m.Name {
			continue
		}
		pos := fset.Position(imp.Pos())
		if len(parts) > 1 && parts[1] == "schema" {
			diags = append(diags, diag(codeTableOwnership, ax.SeverityError, rel, pos.Line, pos.Column,
				fmt.Sprintf("module %q imports %s, the tables of module %q", m.Name, p, other.Name),
				fmt.Sprintf("go through the Service of modules/%s; only the owner queries its tables", other.Name)))
			continue
		}
		if len(parts) > 1 && parts[1] != "events" {
			diags = append(diags, diag(codeModuleBoundary, ax.SeverityError, rel, pos.Line, pos.Column,
				fmt.Sprintf("module %q imports %s, a package inside module %q", m.Name, p, other.Name),
				fmt.Sprintf("use the Service or events that modules/%s exports from its root package", other.Name)))
			continue
		}
		if len(parts) == 1 {
			name := parts[0]
			if imp.Name != nil {
				name = imp.Name.Name
			}
			names[name] = other
		}
	}
	if len(names) == 0 {
		return diags
	}
	goast.Inspect(af, func(n goast.Node) bool {
		sel, ok := n.(*goast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*goast.Ident)
		if !ok {
			return true
		}
		if other, ok := names[id.Name]; ok && other.Private[sel.Sel.Name] {
			pos := fset.Position(sel.Pos())
			diags = append(diags, diag(codeModuleBoundary, ax.SeverityError, rel, pos.Line, pos.Column,
				fmt.Sprintf("module %q uses %s.%s, which is part of module %q's schema or store", m.Name, id.Name, sel.Sel.Name, other.Name),
				fmt.Sprintf("call a method on the Service of modules/%s instead, so it can change its tables freely", other.Name)))
		}
		return true
	})
	return diags
}

var sqlTableRE = regexp.MustCompile("(?i)\\b(?:from|join|into|update|table)\\s+[\"`]?([a-z_][a-z0-9_]*)[\"`]?")

// tableRefs reports SQL in text that names a table another module owns.
func tableRefs(file string, m moduleInfo, text string, owner map[string]string) []ax.Diagnostic {
	var diags []ax.Diagnostic
	seen := map[string]bool{}
	for _, mt := range sqlTableRE.FindAllStringSubmatch(text, -1) {
		t := strings.ToLower(mt[1])
		o, ok := owner[t]
		if !ok || o == m.Dir || o == "database" || seen[t] {
			continue
		}
		seen[t] = true
		diags = append(diags, diag(codeTableOwnership, ax.SeverityError, file, 1, 1,
			fmt.Sprintf("module %q reads or writes table %q, which belongs to %s", m.Name, t, o),
			"go through the owning module's Service; only the owner queries its tables"))
	}
	return diags
}

// checkSchemaDrift warns when schema.go files declare tables that the latest
// migration snapshot does not, or the schema cannot be read.
func checkSchemaDrift(root string) []ax.Diagnostic {
	if !hasNockSchema(root) {
		return nil
	}
	next, err := diff.ParseProject(root)
	if err != nil {
		return []ax.Diagnostic{diag(codeSchemaInvalid, ax.SeverityError, "database/migrations/snapshot.json", 1, 1, "schema: "+err.Error(),
			"fix the schema.go declaration; fletch db generate reads them without running them")}
	}
	prev, err := diff.LoadSnapshot(filepath.Join(root, migrationsDir))
	if err != nil {
		return []ax.Diagnostic{diag(codeSchemaInvalid, ax.SeverityError, migrationsDir+"/snapshot.json", 1, 1, err.Error(), "regenerate it with fletch db generate")}
	}
	res, err := diff.Generate(prev, next, diff.Options{Dialect: diff.SQLite})
	if err != nil || res.Empty() {
		return nil
	}
	return []ax.Diagnostic{diag(codeSchemaDrift, ax.SeverityWarning, migrationsDir+"/snapshot.json", 1, 1,
		fmt.Sprintf("schema.go declares %d change(s) that no migration has: %s", len(res.Changes), summarizeChanges(res.Changes)),
		"run fletch db generate <name> to write the migration, fletch gen to refresh schema_gen.go, then fletch db migrate")}
}

func summarizeChanges(cs []diff.Change) string {
	var parts []string
	for _, c := range cs {
		s := c.Kind + " " + c.Table
		if c.Column != "" {
			s += "." + c.Column
		}
		parts = append(parts, s)
		if len(parts) == 3 {
			break
		}
	}
	out := strings.Join(parts, ", ")
	if len(cs) > 3 {
		out += ", ..."
	}
	return out
}

// checkOpenAPI warns when an openapi.json exists and differs from what the
// routes in the source produce now.
func checkOpenAPI(root string) []ax.Diagnostic {
	old, err := os.ReadFile(filepath.Join(root, openapiFile))
	if err != nil {
		return nil
	}
	fresh, err := buildOpenAPI(root, openapiOptions{Title: openapiTitleOf(old), Version: openapiVersionOf(old)})
	if err != nil || bytes.Equal(old, fresh) {
		return nil
	}
	return []ax.Diagnostic{diag(codeOpenAPIStale, ax.SeverityWarning, openapiFile, 1, 1,
		openapiFile+" no longer matches the routes and types in the source", "run fletch gen openapi")}
}

// cardFieldRE matches field names and hints of a payment card: the number,
// the security code, and the expiry.
var cardFieldRE = regexp.MustCompile(`(?i)cardnumber|cardnum|ccnumber|ccnum|cvv|cvc|cvn|^csc$|securitycode|expmonth|expyear|expirymonth|expiryyear|expirydate|expirationdate|ccexp|cardexp`)

var (
	inputTagRE = regexp.MustCompile(`(?is)<(input|select|textarea)\b([^>]*)>`)
	attrRE     = regexp.MustCompile(`([A-Za-z_:@.][\w:@.-]*)\s*=\s*(?:"([^"]*)"|'([^']*)'|\{([^}]*)\})`)
)

// checkCardFields reports W0314: a template input that looks like a payment
// card field and has a name attribute. The browser sends every named field
// to the server, which would bring the card number into the app's PCI
// scope.
func checkCardFields(t *sourceTree) []ax.Diagnostic {
	var diags []ax.Diagnostic
	for _, p := range t.crest {
		src, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, m := range inputTagRE.FindAllSubmatchIndex(src, -1) {
			attrs := map[string]string{}
			for _, a := range attrRE.FindAllSubmatch(src[m[4]:m[5]], -1) {
				v := string(a[2]) + string(a[3]) + string(a[4])
				attrs[strings.ToLower(string(a[1]))] = v
			}
			name, named := attrs["name"]
			if !named || name == "" {
				continue
			}
			if !looksLikeCardField(attrs) {
				continue
			}
			line, col := lineCol(src, m[0])
			diags = append(diags, diag(codeCardField, ax.SeverityWarning, p, line, col,
				fmt.Sprintf("input name=%q looks like a payment card field; named fields are sent to your server, which puts card data in PCI scope", name),
				"drop the name attribute and collect the card with the payment provider's hosted fields"))
		}
	}
	return diags
}

func looksLikeCardField(attrs map[string]string) bool {
	if ac := strings.ToLower(attrs["autocomplete"]); strings.Contains(ac, "cc-") {
		return true
	}
	for _, k := range []string{"name", "id", "placeholder", "aria-label", "data-field"} {
		v := strings.NewReplacer("-", "", "_", "", " ", "", ".", "").Replace(attrs[k])
		if v != "" && cardFieldRE.MatchString(v) {
			return true
		}
	}
	return false
}
