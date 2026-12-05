package diff

import (
	"fmt"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/nock/schema"
)

// Dialect is the SQL flavor of a generated migration.
type Dialect string

// The SQL dialects a migration can be generated for.
const (
	Postgres Dialect = "postgres"
	SQLite   Dialect = "sqlite"
)

// Rename says that column From of Table is now called To.
type Rename struct {
	Table string `json:"table"`
	From  string `json:"from"`
	To    string `json:"to"`
}

// String formats r as table.from:to, the form ParseRename reads.
func (r Rename) String() string { return r.Table + "." + r.From + ":" + r.To }

// ParseRename reads "table.old:new".
func ParseRename(s string) (Rename, error) {
	tc, to, ok := strings.Cut(s, ":")
	t, from, ok2 := strings.Cut(tc, ".")
	if !ok || !ok2 || t == "" || from == "" || to == "" {
		return Rename{}, fmt.Errorf("diff: rename %q is not table.old:new", s)
	}
	return Rename{Table: t, From: from, To: to}, nil
}

// Options configure Generate.
type Options struct {
	Dialect Dialect
	// Renames are confirmed column renames. A column that disappears while
	// a column of the same type appears is otherwise a drop and an add, and
	// is reported in RenameCandidates.
	Renames []Rename
}

// Change is one schema change, for dry runs and --json output.
type Change struct {
	Kind        string `json:"kind"`
	Table       string `json:"table"`
	Column      string `json:"column,omitempty"`
	Index       string `json:"index,omitempty"`
	Detail      string `json:"detail,omitempty"`
	Destructive bool   `json:"destructive,omitempty"`
}

// The Change kinds.
const (
	CreateTable  = "create_table"
	DropTable    = "drop_table"
	AddColumn    = "add_column"
	DropColumn   = "drop_column"
	RenameColumn = "rename_column"
	AlterColumn  = "alter_column"
	CreateIndex  = "create_index"
	DropIndex    = "drop_index"
	RebuildTable = "rebuild_table"
	// CreateExtension is CREATE EXTENSION IF NOT EXISTS, on Postgres.
	CreateExtension = "create_extension"
)

// Result is a generated migration.
type Result struct {
	Dialect          Dialect  `json:"dialect"`
	Changes          []Change `json:"changes"`
	Warnings         []string `json:"warnings,omitempty"`
	RenameCandidates []Rename `json:"rename_candidates,omitempty"`
	Up               string   `json:"up"`
	Down             string   `json:"down"`
	NoTransaction    bool     `json:"no_transaction,omitempty"`
}

// Empty reports whether there is nothing to migrate.
func (r *Result) Empty() bool { return len(r.Changes) == 0 }

// Destructive reports whether a change drops a table or a column.
func (r *Result) Destructive() bool {
	return slices.ContainsFunc(r.Changes, func(c Change) bool { return c.Destructive })
}

// File renders the migration file with its +fletch directives.
func (r *Result) File() []byte {
	var b strings.Builder
	if r.NoTransaction {
		b.WriteString("-- +fletch no-transaction\n")
	}
	b.WriteString("-- +fletch up\n")
	b.WriteString(r.Up)
	b.WriteString("\n-- +fletch down\n")
	b.WriteString(r.Down)
	return []byte(b.String())
}

// Generate diffs prev (the snapshot; nil for none) against next and returns
// the up and down SQL for opts.Dialect.
func Generate(prev, next *Schema, opts Options) (*Result, error) {
	if opts.Dialect != Postgres && opts.Dialect != SQLite {
		return nil, fmt.Errorf("diff: unknown dialect %q", opts.Dialect)
	}
	if prev == nil {
		prev = &Schema{}
	}
	if opts.Dialect == SQLite {
		prev, next = withoutMethodIndexes(prev), withoutMethodIndexes(next)
	}
	up, err := plan(prev, next, opts.Renames, opts.Dialect)
	if err != nil {
		return nil, err
	}
	inverse := make([]Rename, len(opts.Renames))
	for i, r := range opts.Renames {
		inverse[i] = Rename{Table: r.Table, From: r.To, To: r.From}
	}
	down, err := plan(next, prev, inverse, opts.Dialect)
	if err != nil {
		return nil, err
	}
	res := &Result{
		Dialect:          opts.Dialect,
		Changes:          up.changes,
		Warnings:         up.warnings,
		RenameCandidates: up.candidates,
		NoTransaction:    up.rebuild || down.rebuild,
	}
	res.Up = up.render(res.NoTransaction, opts.Dialect)
	res.Down = down.render(res.NoTransaction, opts.Dialect)
	return res, nil
}

// withoutMethodIndexes returns s without the IndexUsing indexes, which
// SQLite cannot build.
func withoutMethodIndexes(s *Schema) *Schema {
	out := &Schema{Tables: make([]schema.TableSpec, len(s.Tables))}
	for i, t := range s.Tables {
		t.Indexes = slices.DeleteFunc(slices.Clone(t.Indexes), func(ix schema.IndexSpec) bool { return ix.Method != "" })
		out.Tables[i] = t
	}
	return out
}

func hasVector(s *Schema) bool {
	for _, t := range s.Tables {
		for _, c := range t.Columns {
			if c.Type.Kind == schema.KindVector {
				return true
			}
		}
	}
	return false
}

type planned struct {
	stmts      []string
	changes    []Change
	warnings   []string
	candidates []Rename
	rebuild    bool
	preDropped map[string]bool
}

func (p *planned) add(stmt string) { p.stmts = append(p.stmts, stmt) }

func (p *planned) render(noTx bool, d Dialect) string {
	if len(p.stmts) == 0 {
		return ""
	}
	body := strings.Join(p.stmts, "\n") + "\n"
	if !noTx {
		return body
	}
	if d == SQLite && p.rebuild {
		return "PRAGMA foreign_keys = OFF;\nBEGIN;\n" + body + "COMMIT;\nPRAGMA foreign_keys = ON;\n"
	}
	return "BEGIN;\n" + body + "COMMIT;\n"
}

func plan(prev, next *Schema, renames []Rename, d Dialect) (*planned, error) {
	p := &planned{}
	prevSorted, err := SortTables(prev.Tables)
	if err != nil {
		return nil, err
	}
	nextSorted, err := SortTables(next.Tables)
	if err != nil {
		return nil, err
	}
	renameMap := map[string]map[string]string{}
	for _, r := range renames {
		pt, okp := prev.Table(r.Table)
		nt, okn := next.Table(r.Table)
		if !okp || !okn {
			return nil, fmt.Errorf("diff: rename %s: table %q is not in both schemas", r, r.Table)
		}
		_, fromOld := pt.Column(r.From)
		_, fromNew := nt.Column(r.From)
		_, toOld := pt.Column(r.To)
		_, toNew := nt.Column(r.To)
		if !fromOld || fromNew || toOld || !toNew {
			return nil, fmt.Errorf("diff: rename %s: %q must exist only before and %q only after", r, r.From, r.To)
		}
		if renameMap[r.Table] == nil {
			renameMap[r.Table] = map[string]string{}
		}
		renameMap[r.Table][r.From] = r.To
	}

	// An index whose name moves to another table must be dropped before
	// any CREATE INDEX that reuses the name.
	nextIdxTable := map[string]string{}
	for _, t := range next.Tables {
		for _, ix := range t.Indexes {
			nextIdxTable[ix.Name] = t.Name
		}
	}
	for _, t := range prevSorted {
		for _, ix := range t.Indexes {
			if nt, ok := nextIdxTable[ix.Name]; ok && nt != t.Name {
				if p.preDropped == nil {
					p.preDropped = map[string]bool{}
				}
				p.preDropped[ix.Name] = true
				p.add("DROP INDEX IF EXISTS " + q(ix.Name) + ";")
				p.changes = append(p.changes, Change{Kind: DropIndex, Table: t.Name, Index: ix.Name})
			}
		}
	}

	if d == Postgres && hasVector(next) && !hasVector(prev) {
		p.add("CREATE EXTENSION IF NOT EXISTS vector;")
		p.changes = append(p.changes, Change{Kind: CreateExtension, Detail: "vector"})
	}

	for _, t := range nextSorted {
		if _, ok := prev.Table(t.Name); !ok {
			p.createTable(d, t)
			p.changes = append(p.changes, Change{Kind: CreateTable, Table: t.Name})
		}
	}
	for _, t := range nextSorted {
		old, ok := prev.Table(t.Name)
		if !ok {
			continue
		}
		p.alterTable(d, *old, t, renameMap)
	}
	for i := len(prevSorted) - 1; i >= 0; i-- {
		t := prevSorted[i]
		if _, ok := next.Table(t.Name); !ok {
			p.add("DROP TABLE " + q(t.Name) + ";")
			p.changes = append(p.changes, Change{Kind: DropTable, Table: t.Name, Destructive: true})
			p.warnings = append(p.warnings, fmt.Sprintf("DROP TABLE %s deletes all of its rows", t.Name))
		}
	}
	return p, nil
}

func q(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

func sqlType(d Dialect, t schema.Type) string {
	if d == SQLite {
		switch t.Kind {
		case schema.KindInt, schema.KindBigInt, schema.KindSmallInt:
			return "INTEGER"
		case schema.KindBool:
			return "BOOLEAN"
		case schema.KindFloat:
			return "REAL"
		case schema.KindNumeric:
			return "NUMERIC"
		case schema.KindTimestamp, schema.KindTimestamptz:
			return "TIMESTAMP"
		case schema.KindDate:
			return "DATE"
		case schema.KindBytes, schema.KindVector:
			return "BLOB"
		}
		return "TEXT"
	}
	switch t.Kind {
	case schema.KindUUID:
		return "UUID"
	case schema.KindVarChar:
		if t.Length > 0 {
			return fmt.Sprintf("VARCHAR(%d)", t.Length)
		}
		return "VARCHAR"
	case schema.KindInt:
		return "INTEGER"
	case schema.KindBigInt:
		return "BIGINT"
	case schema.KindSmallInt:
		return "SMALLINT"
	case schema.KindBool:
		return "BOOLEAN"
	case schema.KindFloat:
		return "DOUBLE PRECISION"
	case schema.KindNumeric:
		if t.Precision > 0 {
			return fmt.Sprintf("NUMERIC(%d, %d)", t.Precision, t.Scale)
		}
		return "NUMERIC"
	case schema.KindTimestamp:
		return "TIMESTAMP"
	case schema.KindTimestamptz:
		return "TIMESTAMPTZ"
	case schema.KindDate:
		return "DATE"
	case schema.KindJSONB:
		return "JSONB"
	case schema.KindBytes:
		return "BYTEA"
	case schema.KindVector:
		return fmt.Sprintf("vector(%d)", t.VectorDim)
	}
	return "TEXT"
}

// identityPK reports whether c is an integer primary key the database fills.
func identityPK(c schema.ColumnSpec) bool {
	return c.PrimaryKey && c.Type.IsInteger() && c.Default == ""
}

func checkName(table, col string) string { return table + "_" + col + "_check" }
func fkeyName(table, col string) string  { return table + "_" + col + "_fkey" }

func refSQL(r *schema.Reference) string {
	s := "REFERENCES " + q(r.Table) + " (" + q(r.Column) + ")"
	if r.OnDelete != schema.NoAction {
		s += " ON DELETE " + string(r.OnDelete)
	}
	return s
}

func columnSQL(d Dialect, table string, c schema.ColumnSpec) string {
	parts := []string{q(c.Name), sqlType(d, c.Type)}
	if c.PrimaryKey {
		if d == Postgres && identityPK(c) {
			parts = append(parts, "GENERATED BY DEFAULT AS IDENTITY")
		}
		parts = append(parts, "PRIMARY KEY")
	} else if c.NotNull {
		parts = append(parts, "NOT NULL")
	}
	if c.Default != "" {
		parts = append(parts, "DEFAULT "+c.Default)
	}
	if c.Check != "" {
		parts = append(parts, "CONSTRAINT "+q(checkName(table, c.Name))+" CHECK ("+c.Check+")")
	}
	if c.References != nil {
		parts = append(parts, "CONSTRAINT "+q(fkeyName(table, c.Name))+" "+refSQL(c.References))
	}
	return strings.Join(parts, " ")
}

func createTableSQL(d Dialect, name string, t schema.TableSpec) string {
	lines := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		lines[i] = "  " + columnSQL(d, t.Name, c)
	}
	return "CREATE TABLE " + q(name) + " (\n" + strings.Join(lines, ",\n") + "\n);"
}

func indexSQL(table string, ix schema.IndexSpec) string {
	s := "CREATE "
	if ix.Unique {
		s += "UNIQUE "
	}
	cols := make([]string, len(ix.Columns))
	for i, c := range ix.Columns {
		cols[i] = q(c)
		if ix.Opclass != "" {
			cols[i] += " " + ix.Opclass
		}
	}
	s += "INDEX " + q(ix.Name) + " ON " + q(table)
	if ix.Method != "" {
		s += " USING " + ix.Method
	}
	s += " (" + strings.Join(cols, ", ") + ")"
	if ix.Where != "" {
		s += " WHERE " + ix.Where
	}
	return s + ";"
}

func (p *planned) createTable(d Dialect, t schema.TableSpec) {
	p.add(createTableSQL(d, t.Name, t))
	for _, ix := range t.Indexes {
		p.add(indexSQL(t.Name, ix))
	}
}

func sameIndex(a, b schema.IndexSpec) bool {
	return a.Name == b.Name && a.Unique == b.Unique && a.Where == b.Where && a.Method == b.Method && a.Opclass == b.Opclass && slices.Equal(a.Columns, b.Columns)
}

func sameRef(a, b *schema.Reference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// columnDiff lists what changed between two definitions of a column,
// ignoring the Unique flag, which the column's unique index carries.
func columnDiff(a, b schema.ColumnSpec) []string {
	var out []string
	if a.Type != b.Type {
		out = append(out, "type")
	}
	if a.PrimaryKey != b.PrimaryKey {
		out = append(out, "primary_key")
	}
	if a.NotNull != b.NotNull {
		out = append(out, "not_null")
	}
	if a.Default != b.Default {
		out = append(out, "default")
	}
	if a.Check != b.Check {
		out = append(out, "check")
	}
	if !sameRef(a.References, b.References) {
		out = append(out, "references")
	}
	return out
}

// sqliteSimpleAdd reports whether SQLite's ALTER TABLE ADD COLUMN accepts c.
func sqliteSimpleAdd(c schema.ColumnSpec) bool {
	if c.PrimaryKey || c.Unique {
		return false
	}
	def := strings.TrimSpace(c.Default)
	constant := def != "" && !strings.HasPrefix(def, "(") && !strings.HasPrefix(strings.ToUpper(def), "CURRENT_")
	if def != "" && !constant {
		return false
	}
	if c.NotNull && def == "" {
		return false
	}
	return c.References == nil || def == ""
}

func (p *planned) alterTable(d Dialect, old, next schema.TableSpec, renameMap map[string]map[string]string) {
	renamed := renameMap[next.Name]
	// old columns under their new names, with references to renamed
	// columns of any table followed, so a rename alone changes nothing else.
	oldCols := map[string]schema.ColumnSpec{}
	var oldOrder []string
	for _, c := range old.Columns {
		name := c.Name
		if to, ok := renamed[name]; ok {
			name = to
		}
		if c.References != nil {
			r := *c.References
			if to, ok := renameMap[r.Table][r.Column]; ok {
				r.Column = to
			}
			c.References = &r
		}
		oldOrder = append(oldOrder, name)
		oldCols[name] = c
	}
	nextCols := map[string]schema.ColumnSpec{}
	for _, c := range next.Columns {
		nextCols[c.Name] = c
	}

	var added, dropped []schema.ColumnSpec
	type altered struct {
		before, after schema.ColumnSpec
		what          []string
	}
	var changed []altered
	for _, c := range next.Columns {
		o, ok := oldCols[c.Name]
		if !ok {
			added = append(added, c)
			continue
		}
		cmp := o
		cmp.Name = c.Name
		if what := columnDiff(cmp, c); len(what) > 0 {
			changed = append(changed, altered{before: cmp, after: c, what: what})
		}
	}
	for _, name := range oldOrder {
		if _, ok := nextCols[name]; !ok {
			dropped = append(dropped, oldCols[name])
		}
	}
	for _, dc := range dropped {
		for _, ac := range added {
			if dc.Type == ac.Type {
				p.candidates = append(p.candidates, Rename{Table: next.Name, From: dc.Name, To: ac.Name})
			}
		}
	}

	oldIdx := map[string]schema.IndexSpec{}
	for _, ix := range old.Indexes {
		oldIdx[ix.Name] = ix
	}
	newIdx := map[string]schema.IndexSpec{}
	for _, ix := range next.Indexes {
		newIdx[ix.Name] = ix
	}
	var dropIdx, createIdx []schema.IndexSpec
	for _, ix := range old.Indexes {
		if n, ok := newIdx[ix.Name]; !ok || !sameIndex(ix, n) {
			dropIdx = append(dropIdx, ix)
		}
	}
	for _, ix := range next.Indexes {
		if o, ok := oldIdx[ix.Name]; !ok || !sameIndex(o, ix) {
			createIdx = append(createIdx, ix)
		}
	}

	if len(p.preDropped) > 0 {
		kept := dropIdx[:0:0]
		for _, ix := range dropIdx {
			if !p.preDropped[ix.Name] {
				kept = append(kept, ix)
			}
		}
		dropIdx = kept
	}
	for _, ix := range dropIdx {
		p.changes = append(p.changes, Change{Kind: DropIndex, Table: next.Name, Index: ix.Name})
	}
	for _, c := range old.Columns {
		if to, ok := renamed[c.Name]; ok {
			p.changes = append(p.changes, Change{Kind: RenameColumn, Table: next.Name, Column: to, Detail: "from " + c.Name})
		}
	}
	for _, c := range added {
		p.changes = append(p.changes, Change{Kind: AddColumn, Table: next.Name, Column: c.Name})
		if c.NotNull && c.Default == "" && !identityPK(c) {
			p.warnings = append(p.warnings, fmt.Sprintf("adding NOT NULL column %s.%s with no default fails if the table has rows", next.Name, c.Name))
		}
	}
	for _, a := range changed {
		p.changes = append(p.changes, Change{Kind: AlterColumn, Table: next.Name, Column: a.after.Name, Detail: strings.Join(a.what, ",")})
		if slices.Contains(a.what, "type") {
			p.warnings = append(p.warnings, fmt.Sprintf("changing the type of %s.%s may fail or lose data", next.Name, a.after.Name))
		}
	}
	for _, c := range dropped {
		p.changes = append(p.changes, Change{Kind: DropColumn, Table: next.Name, Column: c.Name, Destructive: true})
		p.warnings = append(p.warnings, fmt.Sprintf("DROP COLUMN %s.%s deletes its data", next.Name, c.Name))
	}
	for _, ix := range createIdx {
		p.changes = append(p.changes, Change{Kind: CreateIndex, Table: next.Name, Index: ix.Name})
	}

	if d == SQLite {
		rebuild := len(changed) > 0 || len(dropped) > 0
		for _, c := range added {
			if !sqliteSimpleAdd(c) {
				rebuild = true
			}
		}
		if rebuild {
			for _, ix := range dropIdx {
				p.add("DROP INDEX IF EXISTS " + q(ix.Name) + ";")
			}
			p.rebuildSQLite(old, next, renamed)
			return
		}
	}

	for _, ix := range dropIdx {
		p.add("DROP INDEX " + q(ix.Name) + ";")
	}
	tbl := "ALTER TABLE " + q(next.Name)
	for _, c := range old.Columns {
		to, ok := renamed[c.Name]
		if !ok {
			continue
		}
		p.add(tbl + " RENAME COLUMN " + q(c.Name) + " TO " + q(to) + ";")
		if d == Postgres {
			if c.Check != "" {
				p.add(tbl + " RENAME CONSTRAINT " + q(checkName(next.Name, c.Name)) + " TO " + q(checkName(next.Name, to)) + ";")
			}
			if c.References != nil {
				p.add(tbl + " RENAME CONSTRAINT " + q(fkeyName(next.Name, c.Name)) + " TO " + q(fkeyName(next.Name, to)) + ";")
			}
		}
	}
	for _, c := range added {
		p.add(tbl + " ADD COLUMN " + columnSQL(d, next.Name, c) + ";")
	}
	for _, a := range changed {
		col := tbl + " ALTER COLUMN " + q(a.after.Name)
		for _, w := range a.what {
			switch w {
			case "type":
				typ := sqlType(d, a.after.Type)
				p.add(col + " TYPE " + typ + " USING " + q(a.after.Name) + "::" + typ + ";")
			case "not_null":
				if a.after.NotNull && !a.after.PrimaryKey {
					p.add(col + " SET NOT NULL;")
				} else if !a.after.NotNull {
					p.add(col + " DROP NOT NULL;")
				}
			case "default":
				if a.after.Default == "" {
					p.add(col + " DROP DEFAULT;")
				} else {
					p.add(col + " SET DEFAULT " + a.after.Default + ";")
				}
			case "check":
				name := q(checkName(next.Name, a.after.Name))
				p.add(tbl + " DROP CONSTRAINT IF EXISTS " + name + ";")
				if a.after.Check != "" {
					p.add(tbl + " ADD CONSTRAINT " + name + " CHECK (" + a.after.Check + ");")
				}
			case "references":
				name := q(fkeyName(next.Name, a.after.Name))
				p.add(tbl + " DROP CONSTRAINT IF EXISTS " + name + ";")
				if a.after.References != nil {
					p.add(tbl + " ADD CONSTRAINT " + name + " FOREIGN KEY (" + q(a.after.Name) + ") " + refSQL(a.after.References) + ";")
				}
			case "primary_key":
				p.add(tbl + " DROP CONSTRAINT IF EXISTS " + q(next.Name+"_pkey") + ";")
				if a.after.PrimaryKey {
					p.add(tbl + " ADD PRIMARY KEY (" + q(a.after.Name) + ");")
				}
			}
		}
	}
	for _, c := range dropped {
		p.add(tbl + " DROP COLUMN " + q(c.Name) + ";")
	}
	for _, ix := range createIdx {
		p.add(indexSQL(next.Name, ix))
	}
}

// rebuildSQLite recreates a table SQLite cannot alter in place: create the
// new shape under a temporary name, copy the kept columns, drop the old
// table, rename, and recreate its indexes. The migration turns foreign keys
// off around it, as SQLite's documentation prescribes.
func (p *planned) rebuildSQLite(old, next schema.TableSpec, renamed map[string]string) {
	p.rebuild = true
	p.changes = append(p.changes, Change{Kind: RebuildTable, Table: next.Name, Detail: "SQLite cannot alter this column in place"})
	tmp := "__nock_new_" + next.Name
	p.add(createTableSQL(SQLite, tmp, next))
	from := map[string]string{}
	for _, c := range old.Columns {
		name := c.Name
		if to, ok := renamed[name]; ok {
			name = to
		}
		from[name] = c.Name
	}
	var dst, src []string
	for _, c := range next.Columns {
		if o, ok := from[c.Name]; ok {
			dst = append(dst, q(c.Name))
			src = append(src, q(o))
		}
	}
	if len(dst) > 0 {
		p.add("INSERT INTO " + q(tmp) + " (" + strings.Join(dst, ", ") + ") SELECT " + strings.Join(src, ", ") + " FROM " + q(next.Name) + ";")
	}
	p.add("DROP TABLE " + q(next.Name) + ";")
	p.add("ALTER TABLE " + q(tmp) + " RENAME TO " + q(next.Name) + ";")
	for _, ix := range next.Indexes {
		p.add(indexSQL(next.Name, ix))
	}
}
