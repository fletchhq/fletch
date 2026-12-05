package main

import (
	"context"
	"fmt"
	"go/format"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/nock/diff"
	nockgen "github.com/fletchhq/fletch/nock/gen"
	"github.com/fletchhq/fletch/nock/schema"
)

// adminTarget is a table and the generated Go names that reach it from
// the owning module's package.
type adminTarget struct {
	table  *schema.TableSpec
	mod    string // the module's directory name and package
	qual   string // "schema." when the generated code is in a sub-package
	schImp string // that sub-package's import path, or ""
	row    string // qualified row type
	tbl    string // qualified table variable
	pk     *schema.ColumnSpec
	idType string
}

// col is the qualified column descriptor of c.
func (t adminTarget) col(c string) string { return t.tbl + "." + nockgen.GoName(c) }

// resourceVar is the AdminResources variable of a table's resource.
func resourceVar(table string) string { return camel(table) + "Resource" }

// findAdminTarget reads the project schema and returns table.
func findAdminTarget(table string) (adminTarget, error) {
	s, err := diff.ParseProject(".")
	if err != nil {
		return adminTarget{}, &makeError{Code: "bad_schema", Message: err.Error(), Hint: "fix the schema.go declaration"}
	}
	ts, ok := s.Table(table)
	if !ok {
		return adminTarget{}, &makeError{Code: "no_table", Message: fmt.Sprintf("no module declares table %q", table), Hint: "declare it in modules/<module>/schema.go, or pass --table"}
	}
	if !strings.HasPrefix(ts.Module, "modules/") {
		return adminTarget{}, &makeError{Code: "no_module", Message: fmt.Sprintf("table %q is declared in %s, not in a module", table, ts.Module), Hint: "declare the table in modules/<module>/schema.go"}
	}
	t := adminTarget{table: ts, mod: path.Base(ts.Module)}
	for _, m := range s.Modules {
		if m.Dir == ts.Module && m.SchemaDir != "" {
			mp, err := modulePath()
			if err != nil {
				return adminTarget{}, err
			}
			t.qual, t.schImp = path.Base(m.SchemaDir)+".", mp+"/"+m.SchemaDir
		}
	}
	prefix := ts.GoName
	if prefix == "" {
		prefix = nockgen.GoName(ts.Name)
	}
	t.row, t.tbl = t.qual+prefix+"Row", t.qual+prefix
	for i := range ts.Columns {
		if ts.Columns[i].PrimaryKey {
			if t.pk != nil {
				return adminTarget{}, &makeError{Code: "composite_key", Message: fmt.Sprintf("table %q has a composite primary key", table), Hint: "admin resources need a single-column key"}
			}
			t.pk = &ts.Columns[i]
		}
	}
	if t.pk == nil {
		return adminTarget{}, &makeError{Code: "no_primary_key", Message: fmt.Sprintf("table %q has no primary key", table), Hint: "add one with .PrimaryKey()"}
	}
	t.idType = goTypeOf(t.pk.Type)
	return t, nil
}

func goTypeOf(t schema.Type) string {
	switch t.Kind {
	case schema.KindInt:
		return "int32"
	case schema.KindBigInt:
		return "int64"
	case schema.KindSmallInt:
		return "int16"
	case schema.KindBool:
		return "bool"
	case schema.KindFloat:
		return "float64"
	case schema.KindTimestamp, schema.KindTimestamptz, schema.KindDate:
		return "time.Time"
	case schema.KindJSONB, schema.KindBytes, schema.KindVector:
		return "[]byte"
	}
	return "string"
}

var checkInRE = regexp.MustCompile(`^\s*\(?\s*([a-z_][a-z0-9_]*)\s+IN\s*\(([^)]*)\)\s*\)?\s*$`)

// checkInValues parses CHECK (col IN ('a', 'b')) into its values.
func checkInValues(col, check string) []string {
	m := checkInRE.FindStringSubmatch(check)
	if m == nil || m[1] != col {
		return nil
	}
	var out []string
	for _, v := range strings.Split(m[2], ",") {
		v = strings.TrimSpace(v)
		if len(v) < 2 || v[0] != '\'' || v[len(v)-1] != '\'' {
			return nil
		}
		out = append(out, strings.ReplaceAll(v[1:len(v)-1], "''", "'"))
	}
	return out
}

func indexedColumn(t *schema.TableSpec, c schema.ColumnSpec) bool {
	if c.PrimaryKey || c.Unique {
		return true
	}
	for _, ix := range t.Indexes {
		if len(ix.Columns) > 0 && ix.Columns[0] == c.Name {
			return true
		}
	}
	return false
}

func humanLabel(s string) string {
	s = strings.ReplaceAll(s, "_", " ")
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

var searchableNames = []string{"name", "title", "email", "number", "sku"}

// genField is one generated field: its line, and whether it is a
// required, form-editable value the test must fill.
type genField struct {
	line   string
	col    schema.ColumnSpec
	kind   string
	opts   []string
	target string
}

// resourceSource renders modules/<mod>/admin_<name>.go. deps are the
// resources of referenced tables that exist in the module, by table.
func resourceSource(name string, t adminTarget, deps map[string]adminTarget) (src string, fields []genField, hints []string) {
	ts := t.table
	fn := pascal(name) + "Resource"
	var b strings.Builder
	var params []string
	for _, c := range ts.Columns {
		if c.References != nil {
			if d, ok := deps[c.References.Table]; ok && !slices.ContainsFunc(params, func(p string) bool { return strings.HasPrefix(p, resourceVar(d.table.Name)+" ") }) {
				params = append(params, fmt.Sprintf("%s *sight.Resource[%s, %s]", resourceVar(d.table.Name), d.row, d.idType))
			}
		}
	}
	title := ""
	for _, n := range searchableNames {
		if c, ok := ts.Column(n); ok && c.NotNull && goTypeOf(c.Type) == "string" && !c.PrimaryKey {
			title = "r." + nockgen.GoName(n)
			break
		}
	}
	if title == "" {
		title = fmt.Sprintf(`fmt.Sprintf("%s #%%v", r.%s)`, humanLabel(name), nockgen.GoName(t.pk.Name))
	}
	repoOpts := []string{t.col(t.pk.Name), "sight.Unscoped()"}
	if c, ok := ts.Column("updated_at"); ok && goTypeOf(c.Type) == "time.Time" && c.NotNull {
		repoOpts = append(repoOpts, "sight.Version("+t.col("updated_at")+")")
	}
	for _, c := range ts.Columns {
		if c.PrimaryKey {
			continue
		}
		gt := goTypeOf(c.Type)
		field := nockgen.GoName(c.Name)
		nullable := !c.NotNull && gt != "[]byte"
		getter := fmt.Sprintf("sight.Get(func(r *%s) %s { return r.%s })", t.row, gt, field)
		if nullable {
			getter = fmt.Sprintf("sight.GetNull(func(r *%s) *%s { return r.%s })", t.row, gt, field)
		}
		f := genField{col: c}
		var call string
		switch opts := checkInValues(c.Name, c.Check); {
		case c.References != nil:
			if d, ok := deps[c.References.Table]; ok && gt == d.idType {
				f.kind, f.target = "belongsto", d.table.Name
				call = fmt.Sprintf("sight.BelongsTo(%q, %s, %s)", c.Name, getter, resourceVar(d.table.Name))
				break
			}
			hints = append(hints, fmt.Sprintf("%s.%s references %s: it is a plain field until %s has a resource in this module; then rerun with --force for a BelongsTo", ts.Name, c.Name, c.References.Table, c.References.Table))
			f.kind, call = "number", fmt.Sprintf("sight.Number(%q, %s)", c.Name, getter)
			if gt == "string" {
				f.kind, call = "text", fmt.Sprintf("sight.Text(%q, %s)", c.Name, getter)
			}
		case len(opts) > 0 && gt == "string":
			var os []string
			for _, o := range opts {
				os = append(os, fmt.Sprintf("sight.Opt(%q, %q)", o, humanLabel(o)))
			}
			f.kind, f.opts = "status", opts
			call = fmt.Sprintf("sight.Status(%q, %s, %s).Editable()", c.Name, getter, strings.Join(os, ", "))
		case gt == "string":
			f.kind, call = "text", fmt.Sprintf("sight.Text(%q, %s)", c.Name, getter)
			if c.Type.Kind == schema.KindVarChar && c.Type.Length > 0 {
				call += fmt.Sprintf(".MaxLen(%d)", c.Type.Length)
			}
		case gt == "int64" && strings.HasSuffix(c.Name, "_cents"):
			f.kind, call = "money", fmt.Sprintf("sight.Money(%q, %s, \"USD\")", c.Name, getter)
		case gt == "bool":
			f.kind, call = "toggle", fmt.Sprintf("sight.Toggle(%q, %s)", c.Name, getter)
		case gt == "time.Time" && c.Type.Kind == schema.KindDate:
			f.kind, call = "date", fmt.Sprintf("sight.Date(%q, %s)", c.Name, getter)
		case gt == "time.Time":
			f.kind, call = "datetime", fmt.Sprintf("sight.DateTime(%q, %s)", c.Name, getter)
		case c.Type.Kind == schema.KindJSONB:
			f.kind, call = "json", fmt.Sprintf("sight.JSON(%q, %s)", c.Name, getter)
		case gt == "[]byte":
			hints = append(hints, fmt.Sprintf("%s.%s is binary and has no admin field", ts.Name, c.Name))
			continue
		default:
			f.kind, call = "number", fmt.Sprintf("sight.Number(%q, %s)", c.Name, getter)
		}
		call += ".Col(" + t.col(c.Name) + ")"
		stamp := c.Name == "created_at" || c.Name == "updated_at"
		if !c.NotNull {
			call += ".Nullable()"
		}
		if c.NotNull && c.Default == "" && !stamp && f.kind != "toggle" {
			call += ".Required()"
		}
		if stamp {
			call += ".ExceptOnForms().Sortable()"
		} else if indexedColumn(ts, c) {
			call += ".Sortable()"
		}
		if slices.Contains(searchableNames, c.Name) && gt == "string" {
			call += ".Searchable()"
		}
		f.line = call
		fields = append(fields, f)
	}
	var std []string
	if strings.HasPrefix(title, "fmt.") {
		std = append(std, `"fmt"`)
	}
	if slices.ContainsFunc(fields, func(f genField) bool { return strings.Contains(f.line, "time.Time") }) {
		std = append(std, `"time"`)
	}
	groups := [][]string{std, {`"github.com/fletchhq/sight"`}}
	if t.schImp != "" {
		groups = append(groups, []string{fmt.Sprintf("%q", t.schImp)})
	}
	fmt.Fprintf(&b, "package %s\n\nimport (\n", t.mod)
	first := true
	for _, g := range groups {
		if len(g) == 0 {
			continue
		}
		if !first {
			b.WriteString("\n")
		}
		first = false
		for _, i := range g {
			fmt.Fprintf(&b, "\t%s\n", i)
		}
	}
	b.WriteString(")\n\n")
	fmt.Fprintf(&b, "// %s is the admin resource over the %s table. fletch make resource\n// wrote it; it is yours to change.\n", fn, ts.Name)
	fmt.Fprintf(&b, "func %s(%s) *sight.Resource[%s, %s] {\n", fn, strings.Join(params, ", "), t.row, t.idType)
	fmt.Fprintf(&b, "\treturn sight.NewResource(%q, sight.NockRepo[%s](%s, %s),\n", ts.Name, t.row, t.tbl, strings.Join(repoOpts, ", "))
	fmt.Fprintf(&b, "\t\tsight.Labels(%q, %q), sight.Kind(%q)).\n", humanLabel(name), humanLabel(ts.Name), name)
	fmt.Fprintf(&b, "\t\tKey(func(r *%s) %s { return r.%s }).\n", t.row, t.idType, nockgen.GoName(t.pk.Name))
	fmt.Fprintf(&b, "\t\tTitle(func(r *%s) string { return %s }).\n", t.row, title)
	b.WriteString("\t\tFields(\n")
	for _, f := range fields {
		fmt.Fprintf(&b, "\t\t\t%s,\n", f.line)
	}
	b.WriteString("\t\t)\n}\n")
	out, err := format.Source([]byte(b.String()))
	if err != nil {
		return b.String(), fields, hints
	}
	return string(out), fields, hints
}

const adminModuleFile = `package {{pkg}}

import (
	"github.com/fletchhq/sight"
)

// AdminResources are the module's admin resources and pages.
// bootstrap/admin.go registers them; fletch make resource and fletch make
// admin-page add to them.
func AdminResources() []sight.Registrable {
	return []sight.Registrable{}
}
`

const adminBootstrapFile = `package bootstrap

import (
	"context"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/sight"
)

// adminRoles are the roles of the back office. Each resource needs
// "<kind>:list", "<kind>:view", and so on; fletch ax inspect admin lists
// every permission the panel checks.
var adminRoles = []rbac.Role{
	{Name: "admin", Permissions: []rbac.Permission{"*"}},
}

// adminSubject maps the signed-in user to a subject with roles. It grants
// no role until you decide who may use the back office.
func adminSubject(ctx context.Context, userID string) (rbac.Subject, error) {
	return rbac.Subject{ID: userID}, nil
}

// adminResources lists every module's admin resources. fletch make
// resource adds to it.
func adminResources() []sight.Registrable {
	var out []sight.Registrable
	return out
}

// mountAdmin serves the back office at /{{panel}}.
func mountAdmin(app *fletch.App) error {
	pol, err := rbac.NewPolicy(adminRoles...)
	if err != nil {
		return err
	}
	p := sight.New("{{panel}}", sight.WithPolicy(pol), sight.WithSubject(adminSubject), sight.WithState(sight.MemoryState()))
	if err := p.Register(adminResources()...); err != nil {
		return err
	}
	return fletch.MountAdmin(app, p)
}
`

var mountModulesErrRE = regexp.MustCompile(`(?m)^(\t\treturn nil, fmt\.Errorf\("mount modules: %w", err\)\n\t\}\n)`)

// ensureAdminBootstrap creates bootstrap/admin.go on first use, mounts it in
// bootstrap/app.go, and lists mod's AdminResources in it.
func (m *maker) ensureAdminBootstrap(mod, panel string) error {
	const file = "bootstrap/admin.go"
	if _, err := os.Stat(file); err != nil {
		if err := m.write(file, strings.ReplaceAll(adminBootstrapFile, "{{panel}}", panel)); err != nil {
			return err
		}
	}
	mp, err := modulePath()
	if err != nil {
		return err
	}
	line := "out = append(out, " + mod + ".AdminResources()...)"
	if !m.edit(file, func() bool {
		b, err := os.ReadFile(file)
		if err != nil {
			return false
		}
		src := string(b)
		if strings.Contains(src, line) {
			return true
		}
		i := strings.Index(src, "\tvar out []sight.Registrable\n")
		if i < 0 {
			return false
		}
		at := i + len("\tvar out []sight.Registrable\n")
		src = src[:at] + "\t" + line + "\n" + src[at:]
		if err := os.WriteFile(file, []byte(src), 0o644); err != nil {
			return false
		}
		return addLocalImport(file, mp+"/modules/"+mod)
	}) {
		m.hint("add %s to adminResources in %s", line, file)
	}
	const app = "bootstrap/app.go"
	call := "\tif err := mountAdmin(app); err != nil {\n\t\treturn nil, fmt.Errorf(\"admin: %w\", err)\n\t}\n"
	if !m.edit(app, func() bool {
		b, err := os.ReadFile(app)
		if err != nil {
			return false
		}
		src := string(b)
		if strings.Contains(src, "mountAdmin(app)") {
			return true
		}
		if !mountModulesErrRE.MatchString(src) {
			return false
		}
		src = mountModulesErrRE.ReplaceAllString(src, "${1}"+strings.ReplaceAll(call, "$", "$$"))
		return os.WriteFile(app, []byte(src), 0o644) == nil
	}) {
		m.hint("call mountAdmin(app) in bootstrap/app.go after app.Mount")
	}
	return nil
}

// addLocalImport adds path to the app's own import group of file.
func addLocalImport(file, imp string) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	src := string(b)
	if strings.Contains(src, "\""+imp+"\"") {
		return true
	}
	i := strings.Index(src, "import (\n")
	j := strings.Index(src[max(i, 0):], "\n)\n")
	if i < 0 || j < 0 {
		return false
	}
	end := i + j
	block := src[i+len("import (\n") : end]
	mp, _ := modulePath()
	groups := strings.Split(block, "\n\n")
	last := groups[len(groups)-1]
	if strings.Contains(last, "\""+mp+"/") {
		lines := append(strings.Split(last, "\n"), "\t\""+imp+"\"")
		sortStrings(lines)
		groups[len(groups)-1] = strings.Join(lines, "\n")
	} else {
		groups = append(groups, "\t\""+imp+"\"")
	}
	return os.WriteFile(file, []byte(src[:i]+"import (\n"+strings.Join(groups, "\n\n")+src[end:]), 0o644) == nil
}

// ensureModuleAdmin creates modules/<mod>/admin.go when it is missing.
func (m *maker) ensureModuleAdmin(mod string) (string, error) {
	file := filepath.Join("modules", mod, "admin.go")
	if _, err := os.Stat(file); err != nil {
		if err := m.write(file, strings.ReplaceAll(adminModuleFile, "{{pkg}}", mod)); err != nil {
			return "", err
		}
	}
	return file, nil
}

var adminReturnRE = regexp.MustCompile(`(?m)^\treturn \[\]sight\.Registrable\{(.*)\}$`)

// addToAdminResources declares v := expr in AdminResources (or adds the
// statement expr when v is ""), and adds v to what it returns. A v that is
// already declared gets the new expr, placed after the declarations of the
// variables expr uses and before the first statement that uses v.
func addToAdminResources(file, v, expr string, register bool) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	src := string(b)
	start := strings.Index(src, "func AdminResources() []sight.Registrable {\n")
	loc := adminReturnRE.FindStringSubmatchIndex(src)
	if start < 0 || loc == nil || loc[0] < start {
		return false
	}
	bodyStart := start + len("func AdminResources() []sight.Registrable {\n")
	var lines []string
	if body := src[bodyStart:loc[0]]; body != "" {
		lines = strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	}
	stmt := "\t" + expr
	if v != "" {
		stmt = "\t" + v + " := " + expr
	}
	if slices.Contains(lines, stmt) {
		return true
	}
	uses := func(line, name string) bool {
		return regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`).MatchString(line)
	}
	declared := v != "" && slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, "\t"+v+" := ") })
	lines = slices.DeleteFunc(lines, func(l string) bool { return v != "" && strings.HasPrefix(l, "\t"+v+" := ") })
	at := len(lines)
	if v != "" {
		for i, l := range lines {
			if uses(l, v) {
				at = i
				break
			}
		}
	}
	after := 0
	for i, l := range lines {
		name, _, ok := strings.Cut(strings.TrimSpace(l), " := ")
		if ok && uses(expr, name) {
			after = i + 1
		}
	}
	if after > at {
		return false
	}
	at = max(at, after)
	if v == "" {
		at = len(lines)
	}
	lines = slices.Insert(lines, at, stmt)
	items := strings.TrimSpace(src[loc[2]:loc[3]])
	if register && !declared {
		if items != "" {
			items += ", "
		}
		items += v
	}
	out := src[:bodyStart] + strings.Join(lines, "\n") + "\n\treturn []sight.Registrable{" + items + "}" + src[loc[1]:]
	return os.WriteFile(file, []byte(out), 0o644) == nil
}

// ensureRequires adds mods to go.mod when missing, each at requireVersion.
// An ecosystem module it adds comes from the module proxy, so it hints to
// run go mod tidy for its go.sum lines.
func (m *maker) ensureRequires(mods ...string) error {
	b, err := os.ReadFile("go.mod")
	if err != nil {
		return err
	}
	src := string(b)
	var add, fetch []string
	for _, mod := range mods {
		if !regexp.MustCompile(`(?m)^\s*(require\s+)?` + regexp.QuoteMeta(mod) + `\s+v`).MatchString(src) {
			add = append(add, "\t"+mod+" "+requireVersion(mod)+"\n")
			if isEcosystemModule(mod) {
				fetch = append(fetch, mod)
			}
		}
	}
	if len(fetch) > 0 {
		m.hint("go.mod now requires %s; run go mod tidy to fetch it, then fletch ax sync for its agent skill", strings.Join(fetch, " and "))
	}
	if len(add) == 0 {
		return nil
	}
	if i := strings.Index(src, "require (\n"); i >= 0 {
		at := i + len("require (\n")
		src = src[:at] + strings.Join(add, "") + src[at:]
	} else {
		src += "\nrequire (\n" + strings.Join(add, "") + ")\n"
	}
	return os.WriteFile("go.mod", []byte(src), 0o644)
}

// resource is fletch make resource <name> [--module m] [--table t] [--panel p].
func (m *maker) resource(name string) error {
	table := m.table
	if table == "" {
		table = name
		if s, err := diff.ParseProject("."); err == nil {
			for _, cand := range []string{name, name + "s", name + "es"} {
				if _, ok := s.Table(cand); ok {
					table = cand
					break
				}
			}
		}
	}
	t, err := findAdminTarget(table)
	if err != nil {
		return err
	}
	if m.modFlag != "" && m.modFlag != t.mod {
		return &makeError{Code: "wrong_module", Message: fmt.Sprintf("table %q belongs to module %q, not %q", table, t.mod, m.modFlag), Hint: "a module's admin resources live with its tables; pass --module " + t.mod}
	}
	if err := moduleExists(t.mod); err != nil {
		return err
	}
	if err := m.ensureRequires(adminModule, fletchModule+"/auth/rbac"); err != nil {
		return err
	}
	file, err := m.ensureModuleAdmin(t.mod)
	if err != nil {
		return err
	}
	have, _ := os.ReadFile(file)
	deps := map[string]adminTarget{}
	var depVars []string
	for _, c := range t.table.Columns {
		if c.References == nil || c.References.Table == t.table.Name {
			continue
		}
		if !strings.Contains(string(have), "\t"+resourceVar(c.References.Table)+" := ") {
			continue
		}
		d, err := findAdminTarget(c.References.Table)
		if err != nil || d.mod != t.mod {
			continue
		}
		if _, dup := deps[d.table.Name]; !dup {
			deps[d.table.Name] = d
			depVars = append(depVars, resourceVar(d.table.Name))
		}
	}
	src, fields, hints := resourceSource(name, t, deps)
	if err := m.write(filepath.Join("modules", t.mod, "admin_"+name+".go"), src); err != nil {
		return err
	}
	if err := m.write(filepath.Join("modules", t.mod, "admin_"+name+"_test.go"), resourceTestSource(name, t, fields)); err != nil {
		return err
	}
	expr := pascal(name) + "Resource(" + strings.Join(depVars, ", ") + ")"
	if !m.edit(file, func() bool { return addToAdminResources(file, resourceVar(t.table.Name), expr, true) }) {
		m.hint("add %s := %s to AdminResources in %s", resourceVar(t.table.Name), expr, file)
	}
	if err := m.ensureAdminBootstrap(t.mod, m.panel); err != nil {
		return err
	}
	for _, h := range hints {
		m.hint("%s", h)
	}
	m.hint("go test ./modules/%s/..., then fletch check", t.mod)
	m.hint("the panel keeps saved views and action runs in memory (sight.MemoryState); for several instances, declare sight.Tables in your schema and drop WithState from bootstrap/admin.go")
	return nil
}

// sampleValue is a form value the generated test submits for f.
func sampleValue(f genField, name string) string {
	switch f.kind {
	case "money":
		return "12.34"
	case "number":
		return "7"
	case "toggle":
		return "true"
	case "status":
		return f.opts[0]
	case "date":
		return "2026-01-02"
	case "datetime":
		return "2026-01-02T03:04"
	case "json":
		return "{}"
	}
	if f.col.Type.Kind == schema.KindVarChar && f.col.Type.Length > 0 && f.col.Type.Length < len("Sample "+name) {
		return strings.Repeat("x", f.col.Type.Length)
	}
	return "Sample " + name
}

const resourceTestTemplate = `package {{pkg}}_test

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/sight"
	"github.com/fletchhq/sight/sighttest"

	"{{module}}/modules/{{pkg}}"
)

// new{{Name}}Admin serves the module's admin resources at /admin over a
// migrated in-memory database, for ed, who may manage {{kind}} rows, and
// gus, who may only open the panel.
func new{{Name}}Admin(t *testing.T) *sighttest.Client {
	t.Helper()
	db := sqlite.Memory(t)
	if _, err := migrate.New(db.Database, os.DirFS("../../database/migrations")).Up(t.Context()); err != nil {
		t.Fatal(err)
	}
	pol, err := rbac.NewPolicy(
		rbac.Role{Name: "editor", Permissions: []rbac.Permission{"admin:access", "*"}},
		rbac.Role{Name: "guest", Permissions: []rbac.Permission{"admin:access"}},
	)
	if err != nil {
		t.Fatal(err)
	}
	p := sight.New("admin", sight.WithDB(db), sight.WithState(sight.MemoryState()), sight.WithPolicy(pol), sight.WithAuth(sighttest.Auth()),
		sight.WithCSRFSecret([]byte("{{pkg}}-admin-test-csrf-secret-0123456789")),
		sight.WithSubject(sighttest.Subjects(map[string]rbac.Subject{
			"ed":  {Roles: []string{"editor"}},
			"gus": {Roles: []string{"guest"}},
		})))
	if err := p.Register({{pkg}}.AdminResources()...); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	for _, r := range p.Routes() {
		mux.Handle(r.Prefix, r.Handler)
	}
	return sighttest.New(t, mux)
}

func Test{{Name}}AdminCRUD(t *testing.T) {
	{{skip}}c := new{{Name}}Admin(t)
	ed := c.As("ed")
	f := ed.Live("/admin/{{slug}}/new").Push("form.save", map[string]any{
{{values}}	})
	id, ok := strings.CutPrefix(strings.SplitN(f.Redirect, "?", 2)[0], "/admin/{{slug}}/")
	if !ok || id == "" || f.Err != nil {
		t.Fatalf("create: %+v", f)
	}
	if res := ed.Get("/admin/{{slug}}"); res.Status != http.StatusOK || !strings.Contains(res.Body, "/admin/{{slug}}/"+id) {
		t.Fatalf("the index does not list the new row: %d", res.Status)
	}
	f = ed.Live("/admin/{{slug}}/" + id + "/edit").Push("form.save", map[string]any{
{{values}}	})
	if !strings.HasPrefix(f.Redirect, "/admin/{{slug}}/"+id) || f.Err != nil {
		t.Fatalf("update: %+v", f)
	}
	if res := ed.Post("/admin/{{slug}}/"+id+"/delete", nil); res.Status != http.StatusSeeOther {
		t.Fatalf("delete: %d", res.Status)
	}
	if res := ed.Get("/admin/{{slug}}/" + id); res.Status != http.StatusNotFound {
		t.Fatalf("the deleted row still answers %d", res.Status)
	}
}

func Test{{Name}}AdminDeniesAGuest(t *testing.T) {
	gus := new{{Name}}Admin(t).As("gus")
	for _, p := range []string{"/admin/{{slug}}", "/admin/{{slug}}/new"} {
		if res := gus.Get(p); res.Status != http.StatusForbidden {
			t.Errorf("GET %s as a guest = %d, want 403", p, res.Status)
		}
	}
	if res := gus.Post("/admin/{{slug}}/1/delete", nil); res.Status != http.StatusForbidden {
		t.Errorf("delete as a guest = %d, want 403", res.Status)
	}
}
`

func resourceTestSource(name string, t adminTarget, fields []genField) string {
	var vals strings.Builder
	skip := ""
	for _, f := range fields {
		c := f.col
		if c.Name == "created_at" || c.Name == "updated_at" {
			continue
		}
		if f.kind == "belongsto" || c.References != nil {
			if c.NotNull && c.Default == "" {
				skip = fmt.Sprintf("t.Skip(%q)\n\t", fmt.Sprintf("creating a %s needs a %s row: seed one in new%sAdmin, then remove this Skip", name, c.References.Table, pascal(name)))
			}
			continue
		}
		if !c.NotNull && f.kind != "toggle" {
			continue
		}
		fmt.Fprintf(&vals, "\t\t%q: %q,\n", c.Name, sampleValue(f, name))
	}
	mp, _ := modulePath()
	return strings.NewReplacer("{{pkg}}", t.mod, "{{module}}", mp, "{{Name}}", pascal(name), "{{kind}}", name, "{{slug}}", t.table.Name,
		"{{values}}", vals.String(), "{{skip}}", skip).Replace(resourceTestTemplate)
}

const adminPageGoTemplate = `package {{pkg}}

import (
	"github.com/fletchhq/sight"
	_ "github.com/fletchhq/sight/ui"
	"github.com/fletchhq/fletch/live"
{{imports}})

// {{Name}}Page is an admin page. Its template is admin_page_{{name}}.crest,
// built on the admin/ui components; it renders inside the panel's shell.
type {{Name}}Page struct {
{{fields}}	Title string
	Who   string
}

// Mount runs when the page opens{{mountdoc}}.
func (p *{{Name}}Page) Mount(c *live.Ctx) error {
{{mount}}	p.Who = sight.Actor(c)
	return nil
}
`

const adminPageCrestTemplate = `{type {{Name}}Page}
<section class="page">
  <header class="page-head">
    <div class="page-heading">
      <h1>{p.Title}</h1>
      <p class="lead">Signed in as {p.Who}.</p>
    </div>
  </header>
  <ui.Card Title="{{Title}}">
    <div class="card-body">
      <ui.EmptyState Icon="file-text" Text="Edit admin_page_{{name}}.crest to build this page." />
    </div>
  </ui.Card>
</section>
`

// adminPage is fletch make admin-page <name> [--module m] [--record r].
func (m *maker) adminPage(ctx context.Context, name string, stderr io.Writer) error {
	mod := m.modFlag
	var rec adminTarget
	if m.record != "" {
		t, err := findAdminTarget(m.record)
		if err != nil {
			return err
		}
		if mod != "" && mod != t.mod {
			return &makeError{Code: "wrong_module", Message: fmt.Sprintf("resource %q belongs to module %q, not %q", m.record, t.mod, mod), Hint: "pass --module " + t.mod}
		}
		mod, rec = t.mod, t
	}
	if mod == "" {
		return &makeError{Code: "no_module", Message: "admin-page needs --module, or --record with a resource", Hint: "fletch make admin-page " + name + " --module <module>"}
	}
	if err := moduleExists(mod); err != nil {
		return err
	}
	if err := m.ensureRequires(adminModule, fletchModule+"/auth/rbac"); err != nil {
		return err
	}
	file, err := m.ensureModuleAdmin(mod)
	if err != nil {
		return err
	}
	if rec.table != nil {
		have, _ := os.ReadFile(file)
		if !strings.Contains(string(have), "\t"+resourceVar(rec.table.Name)+" := ") {
			return &makeError{Code: "no_resource", Message: fmt.Sprintf("module %q has no admin resource for %q", mod, rec.table.Name), Hint: "run fletch make resource first"}
		}
	}
	vars := []string{"{{pkg}}", mod, "{{name}}", name, "{{Name}}", pascal(name), "{{Title}}", humanLabel(name)}
	goVars := append(slices.Clone(vars), "{{imports}}", "", "{{fields}}", "", "{{mountdoc}}", "", "{{mount}}", "\tp.Title = \""+humanLabel(name)+"\"\n")
	if rec.table != nil {
		imports := ""
		if rec.schImp != "" {
			imports = "\n\t\"" + rec.schImp + "\"\n"
		}
		goVars = append(slices.Clone(vars),
			"{{imports}}", imports,
			"{{fields}}", fmt.Sprintf("\tres *sight.Resource[%s, %s]\n", rec.row, rec.idType),
			"{{mountdoc}}", ", for the record sight.CurrentRecord loads through the resource",
			"{{mount}}", fmt.Sprintf("\tif _, err := sight.CurrentRecord(c, p.res); err != nil {\n\t\treturn err\n\t}\n\tp.Title = \"%s #\" + sight.CurrentID(c)\n", humanLabel(name)))
	}
	base := filepath.Join("modules", mod, "admin_page_"+name)
	goSrc := m.fill(adminPageGoTemplate, goVars...)
	if b, err := format.Source([]byte(goSrc)); err == nil {
		goSrc = string(b)
	}
	if err := m.write(base+".go", goSrc); err != nil {
		return err
	}
	if err := m.write(base+".crest", m.fill(adminPageCrestTemplate, vars...)); err != nil {
		return err
	}
	if err := genViews(ctx, "./modules/"+mod, stderr); err != nil {
		return err
	}
	slug := strings.ReplaceAll(name, "_", "-")
	var expr string
	if rec.table != nil {
		v := resourceVar(rec.table.Name)
		expr = fmt.Sprintf(`%s.Pages(sight.RecordPage[%s, %s](%q, %q, func() live.Component { return &%sPage{res: %s} }, sight.Can("%s:%s")))`,
			v, rec.row, rec.idType, slug, humanLabel(name), pascal(name), v, mod, slug)
		if !m.edit(file, func() bool {
			return addToAdminResources(file, "", expr, false) && addImport(file, "github.com/fletchhq/fletch/live") && (rec.schImp == "" || addLocalImport(file, rec.schImp))
		}) {
			m.hint("add %s to AdminResources in %s", expr, file)
		}
	} else {
		v := camel(name) + "Page"
		expr = fmt.Sprintf(`sight.CustomPage(%q, %q, func() live.Component { return &%sPage{} }, sight.Can("%s:%s"))`, slug, humanLabel(name), pascal(name), mod, slug)
		if !m.edit(file, func() bool {
			return addToAdminResources(file, v, expr, true) && addImport(file, "github.com/fletchhq/fletch/live")
		}) {
			m.hint("add %s := %s to AdminResources in %s", v, expr, file)
		}
	}
	if err := m.ensureAdminBootstrap(mod, m.panel); err != nil {
		return err
	}
	m.hint("grant the page's permission (fletch ax inspect admin lists it) to the roles in bootstrap/admin.go")
	return nil
}
