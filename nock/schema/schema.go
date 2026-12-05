// Package schema is nock's declarative table DSL. Each module declares its
// tables in schema.go:
//
//	var Tables = []*schema.TableDef{
//		schema.Table("listings",
//			schema.Col("id").UUID().PrimaryKey(),
//			schema.Col("agent_id").UUID().NotNull().References("agents.id").OnDelete(schema.Cascade),
//			schema.Col("title").Text().NotNull(),
//			schema.Timestamps(),
//		).Index("agent_id"),
//	}
//
// `fletch db generate` reads these files as Go source (nothing is compiled
// or run), so arguments must be literals, constants of this package, or
// string constants declared in the same file. Name the variable something
// other than a table's generated descriptor (Listings), which nock gen
// declares in the same package.
package schema

import (
	"fmt"
	"strings"
)

// Kind is a portable column type.
type Kind string

// The portable column types.
const (
	KindUUID        Kind = "uuid"
	KindText        Kind = "text"
	KindVarChar     Kind = "varchar"
	KindInt         Kind = "int"
	KindBigInt      Kind = "bigint"
	KindSmallInt    Kind = "smallint"
	KindBool        Kind = "bool"
	KindFloat       Kind = "float"
	KindNumeric     Kind = "numeric"
	KindTimestamp   Kind = "timestamp"
	KindTimestamptz Kind = "timestamptz"
	KindDate        Kind = "date"
	KindJSONB       Kind = "jsonb"
	KindBytes       Kind = "bytes"
	KindVector      Kind = "vector"
)

// Type is a column type with its parameters.
type Type struct {
	Kind      Kind `json:"kind"`
	Length    int  `json:"length,omitempty"`
	Precision int  `json:"precision,omitempty"`
	Scale     int  `json:"scale,omitempty"`
	VectorDim int  `json:"vector_dim,omitempty"`
}

// IsInteger reports whether t is INT, BIGINT, or SMALLINT.
func (t Type) IsInteger() bool {
	return t.Kind == KindInt || t.Kind == KindBigInt || t.Kind == KindSmallInt
}

// Action is a foreign key's ON DELETE action.
type Action string

// The ON DELETE actions. NoAction emits no clause.
const (
	NoAction Action = ""
	Cascade  Action = "CASCADE"
	SetNull  Action = "SET NULL"
	Restrict Action = "RESTRICT"
)

// Reference is a foreign key target.
type Reference struct {
	Table    string `json:"table"`
	Column   string `json:"column"`
	OnDelete Action `json:"on_delete,omitempty"`
}

// ColumnSpec is a column's definition.
type ColumnSpec struct {
	Name       string     `json:"name"`
	Type       Type       `json:"type"`
	PrimaryKey bool       `json:"primary_key,omitempty"`
	NotNull    bool       `json:"not_null,omitempty"`
	Default    string     `json:"default,omitempty"`
	Unique     bool       `json:"unique,omitempty"`
	Check      string     `json:"check,omitempty"`
	References *Reference `json:"references,omitempty"`
}

// IndexSpec is an index's definition. Method and Opclass, set by
// IndexUsing, are Postgres access methods such as hnsw; SQLite has no such
// index, so migrations for SQLite leave the index out.
type IndexSpec struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
	Unique  bool     `json:"unique,omitempty"`
	Where   string   `json:"where,omitempty"`
	Method  string   `json:"method,omitempty"`
	Opclass string   `json:"opclass,omitempty"`
}

// TableSpec is a table's definition. Module is the directory that declares
// it, filled in by the schema parser. GoName is set by TableDef.GoName and
// only affects generated code, so the migration snapshot leaves it out.
type TableSpec struct {
	Name    string       `json:"name"`
	Module  string       `json:"module,omitempty"`
	GoName  string       `json:"-"`
	Columns []ColumnSpec `json:"columns"`
	Indexes []IndexSpec  `json:"indexes,omitempty"`
}

// Column returns the column called name.
func (t *TableSpec) Column(name string) (*ColumnSpec, bool) {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			return &t.Columns[i], true
		}
	}
	return nil, false
}

// Part is a column, or a group of columns from Timestamps, in a Table.
type Part interface {
	columnDefs() []*ColumnDef
}

// ColumnDef builds a column. Methods return the receiver for chaining.
type ColumnDef struct{ c ColumnSpec }

// Col starts a column. Set its type with one of the type methods.
func Col(name string) *ColumnDef { return &ColumnDef{c: ColumnSpec{Name: name}} }

func (d *ColumnDef) columnDefs() []*ColumnDef { return []*ColumnDef{d} }

// Spec returns the column's definition.
func (d *ColumnDef) Spec() ColumnSpec {
	c := d.c
	if c.References != nil {
		r := *c.References
		c.References = &r
	}
	return c
}

func (d *ColumnDef) typ(t Type) *ColumnDef { d.c.Type = t; return d }

// UUID makes the column a UUID.
func (d *ColumnDef) UUID() *ColumnDef { return d.typ(Type{Kind: KindUUID}) }

// Text makes the column unbounded text.
func (d *ColumnDef) Text() *ColumnDef { return d.typ(Type{Kind: KindText}) }

// VarChar makes the column VARCHAR(n).
func (d *ColumnDef) VarChar(n int) *ColumnDef { return d.typ(Type{Kind: KindVarChar, Length: n}) }

// Int makes the column a 32-bit integer.
func (d *ColumnDef) Int() *ColumnDef { return d.typ(Type{Kind: KindInt}) }

// BigInt makes the column a 64-bit integer.
func (d *ColumnDef) BigInt() *ColumnDef { return d.typ(Type{Kind: KindBigInt}) }

// SmallInt makes the column a 16-bit integer.
func (d *ColumnDef) SmallInt() *ColumnDef { return d.typ(Type{Kind: KindSmallInt}) }

// Bool makes the column a boolean.
func (d *ColumnDef) Bool() *ColumnDef { return d.typ(Type{Kind: KindBool}) }

// Float makes the column a double-precision float.
func (d *ColumnDef) Float() *ColumnDef { return d.typ(Type{Kind: KindFloat}) }

// Timestamp makes the column a timestamp without time zone.
func (d *ColumnDef) Timestamp() *ColumnDef { return d.typ(Type{Kind: KindTimestamp}) }

// Timestamptz makes the column a timestamp with time zone.
func (d *ColumnDef) Timestamptz() *ColumnDef { return d.typ(Type{Kind: KindTimestamptz}) }

// Date makes the column a date.
func (d *ColumnDef) Date() *ColumnDef { return d.typ(Type{Kind: KindDate}) }

// JSONB makes the column JSON, stored as JSONB on Postgres.
func (d *ColumnDef) JSONB() *ColumnDef { return d.typ(Type{Kind: KindJSONB}) }

// Bytes makes the column binary, BYTEA on Postgres.
func (d *ColumnDef) Bytes() *ColumnDef { return d.typ(Type{Kind: KindBytes}) }

// Vector makes the column an embedding of dim float32 values: pgvector's
// vector(dim) on Postgres, a BLOB of little-endian float32s on SQLite.
func (d *ColumnDef) Vector(dim int) *ColumnDef { return d.typ(Type{Kind: KindVector, VectorDim: dim}) }

// Numeric is NUMERIC(precision, scale).
func (d *ColumnDef) Numeric(precision, scale int) *ColumnDef {
	return d.typ(Type{Kind: KindNumeric, Precision: precision, Scale: scale})
}

// PrimaryKey makes the column the primary key; it implies NOT NULL. An
// integer primary key with no Default is generated by the database
// (IDENTITY on Postgres, the rowid on SQLite).
func (d *ColumnDef) PrimaryKey() *ColumnDef { d.c.PrimaryKey, d.c.NotNull = true, true; return d }

// NotNull forbids NULL.
func (d *ColumnDef) NotNull() *ColumnDef { d.c.NotNull = true; return d }

// Null allows NULL (the default).
func (d *ColumnDef) Null() *ColumnDef { d.c.NotNull = false; return d }

// Default sets the DEFAULT expression, as SQL: Default("0"),
// Default("'draft'"), Default("CURRENT_TIMESTAMP").
func (d *ColumnDef) Default(expr string) *ColumnDef { d.c.Default = expr; return d }

// Unique adds a unique index on the column alone.
func (d *ColumnDef) Unique() *ColumnDef { d.c.Unique = true; return d }

// Check adds CHECK (expr).
func (d *ColumnDef) Check(expr string) *ColumnDef { d.c.Check = expr; return d }

// References makes the column a foreign key to "table.column".
func (d *ColumnDef) References(target string) *ColumnDef {
	t, c, _ := strings.Cut(target, ".")
	d.c.References = &Reference{Table: t, Column: c}
	return d
}

// OnDelete sets the ON DELETE action of the column's foreign key.
func (d *ColumnDef) OnDelete(a Action) *ColumnDef {
	if d.c.References == nil {
		d.c.References = &Reference{}
	}
	d.c.References.OnDelete = a
	return d
}

// Columns is a group of columns.
type Columns []*ColumnDef

func (cs Columns) columnDefs() []*ColumnDef { return cs }

// Timestamps returns created_at and updated_at: TIMESTAMPTZ NOT NULL DEFAULT
// CURRENT_TIMESTAMP.
func Timestamps() Columns {
	return Columns{
		Col("created_at").Timestamptz().NotNull().Default("CURRENT_TIMESTAMP"),
		Col("updated_at").Timestamptz().NotNull().Default("CURRENT_TIMESTAMP"),
	}
}

// SoftDeletes returns deleted_at: a nullable TIMESTAMPTZ that is NULL while
// the row is live. Pair it with UniquePartialIndex(..., "deleted_at IS NULL",
// ...) so a trashed row does not hold its unique values.
func SoftDeletes() Columns { return SoftDeletesColumn("deleted_at") }

// SoftDeletesColumn is SoftDeletes with another column name.
func SoftDeletesColumn(name string) Columns {
	return Columns{Col(name).Timestamptz().Null()}
}

// TableDef builds a table. Methods return the receiver for chaining.
type TableDef struct{ t TableSpec }

// Table declares a table with its columns.
func Table(name string, parts ...Part) *TableDef {
	d := &TableDef{t: TableSpec{Name: name}}
	for _, p := range parts {
		for _, c := range p.columnDefs() {
			d.t.Columns = append(d.t.Columns, c.Spec())
			if c.c.Unique {
				d.addIndex(IndexSpec{Columns: []string{c.c.Name}, Unique: true})
			}
		}
	}
	return d
}

func (d *TableDef) addIndex(ix IndexSpec) *TableDef {
	if ix.Name == "" {
		suffix := "idx"
		if ix.Unique {
			suffix = "key"
		}
		ix.Name = fmt.Sprintf("%s_%s_%s", d.t.Name, strings.Join(ix.Columns, "_"), suffix)
	}
	d.t.Indexes = append(d.t.Indexes, ix)
	return d
}

// Index adds an index named <table>_<cols>_idx.
func (d *TableDef) Index(cols ...string) *TableDef { return d.addIndex(IndexSpec{Columns: cols}) }

// Unique adds a unique index named <table>_<cols>_key.
func (d *TableDef) Unique(cols ...string) *TableDef {
	return d.addIndex(IndexSpec{Columns: cols, Unique: true})
}

// IndexNamed adds an index called name, for adopting an existing index
// such as users_stripe_id_index.
func (d *TableDef) IndexNamed(name string, cols ...string) *TableDef {
	return d.addIndex(IndexSpec{Name: name, Columns: cols})
}

// UniqueNamed adds a unique index called name.
func (d *TableDef) UniqueNamed(name string, cols ...string) *TableDef {
	return d.addIndex(IndexSpec{Name: name, Columns: cols, Unique: true})
}

// PartialIndex adds an index on cols over the rows where whereExpr holds.
func (d *TableDef) PartialIndex(name, whereExpr string, cols ...string) *TableDef {
	return d.addIndex(IndexSpec{Name: name, Columns: cols, Where: whereExpr})
}

// UniquePartialIndex adds CREATE UNIQUE INDEX name ... WHERE whereExpr: cols
// are unique among the rows where whereExpr holds, such as one active
// subscription per user.
func (d *TableDef) UniquePartialIndex(name, whereExpr string, cols ...string) *TableDef {
	return d.addIndex(IndexSpec{Name: name, Columns: cols, Unique: true, Where: whereExpr})
}

// IndexUsing adds CREATE INDEX name ON table USING method (col opclass, ...)
// on Postgres, such as IndexUsing("docs_embedding_idx", "hnsw",
// "vector_cosine_ops", "embedding"). opclass may be empty. Migrations for
// SQLite skip the index.
func (d *TableDef) IndexUsing(name, method, opclass string, cols ...string) *TableDef {
	return d.addIndex(IndexSpec{Name: name, Columns: cols, Method: method, Opclass: opclass})
}

// GoName sets the Go name fletch gen uses for the table in place of the one
// derived from the table name: the descriptor variable is name, the types
// are nameRow, nameNew, namePatch, and nameTable, and relations and loaders
// start with name. Use it when the derived name collides with another
// declaration in the package. Row field names and SQL are unchanged.
func (d *TableDef) GoName(name string) *TableDef { d.t.GoName = name; return d }

// Spec returns the table's definition.
func (d *TableDef) Spec() TableSpec {
	t := d.t
	t.Columns = make([]ColumnSpec, len(d.t.Columns))
	for i, c := range d.t.Columns {
		t.Columns[i] = (&ColumnDef{c: c}).Spec()
	}
	t.Indexes = make([]IndexSpec, len(d.t.Indexes))
	for i, ix := range d.t.Indexes {
		ix.Columns = append([]string(nil), ix.Columns...)
		t.Indexes[i] = ix
	}
	if len(t.Indexes) == 0 {
		t.Indexes = nil
	}
	return t
}
