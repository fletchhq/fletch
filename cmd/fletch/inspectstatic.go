package main

import (
	"context"
	"fmt"
	"io"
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
	res := schemaResult{File: "modules/*/schema.go", Source: "nock", Tables: []schemaTable{}}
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
	Files   []string      `json:"files"`
}

// inspectModules lists modules/*: the tables each owns, the routes its
// files register, and whether bootstrap mounts it.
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
		entries, _ := os.ReadDir(filepath.Join(root, filepath.FromSlash(m.Dir)))
		for _, e := range entries {
			if !e.IsDir() {
				r.Files = append(r.Files, e.Name())
			}
		}
		out = append(out, r)
	}
	return out, nil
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
			fmt.Fprintf(w, "%s (%s)\n  tables: %s\n", m.Name, state, orNone(m.Tables))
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
