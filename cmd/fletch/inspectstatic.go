package main

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/nock/diff"
	"github.com/fletchhq/fletch/nock/schema"
)

// staticSections are the sections of `fletch ax inspect` that read the
// source tree and never build or run the app.
var staticSections = []string{"modules", "schema", "openapi"}

func isStaticSection(s string) bool { return slices.Contains(staticSections, s) }

// staticSection answers one of staticSections.
func staticSection(ctx context.Context, section string) (any, error) {
	switch section {
	case "modules":
		return inspectModules(".")
	case "schema":
		return loadSchema(ctx, "")
	case "openapi":
		b, err := buildOpenAPI(".", openapiOptions{})
		if err != nil {
			return nil, err
		}
		return jsonRaw(b), nil
	}
	return nil, &ax.ToolError{Code: "bad_arguments", Message: "unknown section " + section}
}

type jsonRaw []byte

func (j jsonRaw) MarshalJSON() ([]byte, error) { return j, nil }

// nockSchema reads the declared tables and compares them with the snapshot.
// It works the same for SQLite and Postgres: nothing is connected to.
func nockSchema(root, only string) (schemaResult, error) {
	s, err := diff.ParseProject(root)
	if err != nil {
		return schemaResult{}, &ax.ToolError{Code: "bad_schema", Message: err.Error(), Hint: "fix the schema.go declaration"}
	}
	res := schemaResult{File: "modules/*/schema.go, modules/*/schema/schema.go", Source: "nock", Tables: []schemaTable{}}
	if _, err := os.Stat(filepath.Join(root, "database", "schema.go")); err == nil {
		res.File += ", database/schema.go"
	}
	for _, t := range s.Tables {
		if only != "" && t.Name != only {
			continue
		}
		res.Tables = append(res.Tables, nockTable(t))
	}
	if only != "" && len(res.Tables) == 0 {
		return schemaResult{}, &ax.ToolError{Code: "no_table", Message: "no module declares table " + only}
	}
	snapFile := filepath.ToSlash(filepath.Join(migrationsDir, diff.SnapshotFile))
	prev, err := diff.LoadSnapshot(filepath.Join(root, migrationsDir))
	if err != nil {
		return schemaResult{}, &ax.ToolError{Code: "bad_snapshot", Message: err.Error(), Hint: "regenerate it with fletch db generate"}
	}
	d, err := diff.Generate(prev, s, diff.Options{Dialect: diff.SQLite})
	if err != nil {
		return schemaResult{}, err
	}
	res.Snapshot = &schemaSnapshot{File: snapFile, InSync: d.Empty()}
	for _, c := range d.Changes {
		x := c.Kind + " " + c.Table
		if c.Column != "" {
			x += "." + c.Column
		}
		res.Snapshot.Pending = append(res.Snapshot.Pending, x)
	}
	return res, nil
}

func nockTable(t schema.TableSpec) schemaTable {
	out := schemaTable{Name: t.Name, Module: t.Module, Columns: []schemaColumn{}}
	for _, c := range t.Columns {
		out.Columns = append(out.Columns, schemaColumn{Name: c.Name, Type: nockType(c.Type), NotNull: c.NotNull, PrimaryKey: c.PrimaryKey, Default: c.Default})
		if c.References != nil {
			out.ForeignKeys = append(out.ForeignKeys, schemaFK{Columns: []string{c.Name}, RefTable: c.References.Table, RefColumns: []string{c.References.Column}})
		}
		if c.Unique {
			out.Indexes = append(out.Indexes, schemaIndex{Name: t.Name + "_" + c.Name + "_key", Columns: []string{c.Name}, Unique: true})
		}
	}
	for _, ix := range t.Indexes {
		out.Indexes = append(out.Indexes, schemaIndex{Name: ix.Name, Columns: ix.Columns, Unique: ix.Unique})
	}
	return out
}

func nockType(t schema.Type) string {
	switch t.Kind {
	case schema.KindVarChar:
		if t.Length > 0 {
			return fmt.Sprintf("varchar(%d)", t.Length)
		}
	case schema.KindNumeric:
		if t.Precision > 0 {
			return fmt.Sprintf("numeric(%d,%d)", t.Precision, t.Scale)
		}
	}
	return string(t.Kind)
}

type moduleRoute struct {
	Method  string `json:"method"`
	Pattern string `json:"pattern"`
	Name    string `json:"name,omitempty"`
	File    string `json:"file"`
}

type moduleReport struct {
	Name    string        `json:"name"`
	Dir     string        `json:"dir"`
	Mounted bool          `json:"mounted"`
	Tables  []string      `json:"tables"`
	Routes  []moduleRoute `json:"routes"`
	// Jobs are the kinds its JobArgs types return, Topics the names of the
	// pub/sub topics it declares, and Policies its *Policy types.
	Jobs     []string `json:"jobs"`
	Topics   []string `json:"topics"`
	Policies []string `json:"policies"`
	Files    []string `json:"files"`
}

// inspectModules lists modules/*: the tables each owns, the routes its
// files register, its jobs, topics, and policies, and whether bootstrap
// mounts it.
func inspectModules(root string) ([]moduleReport, error) {
	mods, err := listModules(root)
	if err != nil {
		return nil, err
	}
	modPath, _ := moduleOf(root)
	mounted := mountedModules(root, modPath)
	tables := map[string][]string{}
	if hasNockSchema(root) {
		if s, err := diff.ParseProject(root); err == nil {
			for _, t := range s.Tables {
				tables[t.Module] = append(tables[t.Module], t.Name)
			}
		}
	}
	tree, err := scanTree(root)
	if err != nil {
		return nil, err
	}
	routes := findRoutes(tree)
	out := []moduleReport{}
	for _, m := range mods {
		r := moduleReport{Name: m.Name, Dir: m.Dir, Mounted: mounted[m.Name], Tables: tables[m.Dir], Routes: []moduleRoute{}, Files: []string{}}
		if r.Tables == nil {
			r.Tables = []string{}
		}
		for _, fr := range routes {
			f := filepath.ToSlash(fr.file)
			if rel, err := filepath.Rel(root, fr.file); err == nil {
				f = filepath.ToSlash(rel)
			}
			if strings.HasPrefix(f, m.Dir+"/") {
				r.Routes = append(r.Routes, moduleRoute{Method: fr.method, Pattern: fr.pattern, Name: fr.name, File: f})
			}
		}
		dir := filepath.Join(root, filepath.FromSlash(m.Dir))
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !e.IsDir() {
				r.Files = append(r.Files, e.Name())
			}
		}
		r.Jobs, r.Topics, r.Policies = moduleDeclarations(dir)
		out = append(out, r)
	}
	return out, nil
}

// moduleDeclarations finds, in the non-test Go files of dir, the job kinds
// that Kind methods return as string literals, the topic names passed to
// NewTopic, and the types named *Policy. Each list is sorted and non-nil.
func moduleDeclarations(dir string) (jobs, topics, policies []string) {
	seen := map[string]map[string]bool{"jobs": {}, "topics": {}, "policies": {}}
	add := func(kind, name string) { seen[kind][name] = true }
	files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
	fset := token.NewFileSet()
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, _ := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if f == nil {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.FuncDecl:
				if x.Recv != nil && x.Name.Name == "Kind" && x.Body != nil && len(x.Body.List) == 1 {
					if ret, ok := x.Body.List[0].(*ast.ReturnStmt); ok && len(ret.Results) == 1 {
						if lit, ok := stringLit(ret.Results[0]); ok {
							add("jobs", lit)
						}
					}
				}
			case *ast.TypeSpec:
				if strings.HasSuffix(x.Name.Name, "Policy") && x.Name.IsExported() {
					add("policies", x.Name.Name)
				}
			case *ast.CallExpr:
				if calleeName(x.Fun) == "NewTopic" && len(x.Args) >= 1 {
					if lit, ok := stringLit(x.Args[0]); ok {
						add("topics", lit)
					}
				}
			}
			return true
		})
	}
	sorted := func(m map[string]bool) []string { return orEmpty(slices.Sorted(maps.Keys(m))) }
	return sorted(seen["jobs"]), sorted(seen["topics"]), sorted(seen["policies"])
}

// calleeName is the function name of a call such as NewTopic(...),
// pubsub.NewTopic(...), or pubsub.NewTopic[T](...).
func calleeName(fun ast.Expr) string {
	switch x := fun.(type) {
	case *ast.IndexExpr:
		return calleeName(x.X)
	case *ast.IndexListExpr:
		return calleeName(x.X)
	case *ast.SelectorExpr:
		return x.Sel.Name
	case *ast.Ident:
		return x.Name
	}
	return ""
}

// printStaticSection prints a static section as text.
func printStaticSection(w io.Writer, section string, v any) {
	switch x := v.(type) {
	case []moduleReport:
		if len(x) == 0 {
			fmt.Fprintln(w, "no modules")
		}
		for _, m := range x {
			state := "mounted"
			if !m.Mounted {
				state = "NOT MOUNTED"
			}
			fmt.Fprintf(w, "%s (%s)\n  tables:   %s\n", m.Name, state, orNone(m.Tables))
			fmt.Fprintf(w, "  jobs:     %s\n  topics:   %s\n  policies: %s\n", orNone(m.Jobs), orNone(m.Topics), orNone(m.Policies))
			for _, r := range m.Routes {
				fmt.Fprintf(w, "  %-7s %s\n", r.Method, r.Pattern)
			}
		}
	case schemaResult:
		fmt.Fprintf(w, "schema from %s\n", x.File)
		for _, t := range x.Tables {
			fmt.Fprintf(w, "\n%s (%s)\n", t.Name, t.Module)
			for _, c := range t.Columns {
				fmt.Fprintf(w, "  %-20s %s\n", c.Name, c.Type)
			}
		}
		if x.Snapshot != nil {
			if x.Snapshot.InSync {
				fmt.Fprintf(w, "\n%s matches the schema\n", x.Snapshot.File)
			} else {
				fmt.Fprintf(w, "\n%s is behind: %s\n", x.Snapshot.File, strings.Join(x.Snapshot.Pending, ", "))
			}
		}
	}
}
