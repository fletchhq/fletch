package nock

// TableRef is anything that names a table: a generated table descriptor, a
// Table, or a CTE name from T.
type TableRef interface {
	TableName() string
}

// Table names a table or a CTE.
type Table struct{ name string }

// T returns a reference to the table or CTE called name.
func T(name string) Table { return Table{name: name} }

// TableName returns the name.
func (t Table) TableName() string { return t.name }

// Column is a column in a select list, a conflict target, or an assignment.
type Column interface {
	Expr
	TableName() string
	ColumnName() string
}

// Col is a typed column. Its predicates take values of type T, so comparing
// a UUID column with an int does not compile. For a nullable column T is the
// non-pointer type; use IsNull, SetNull, or Optional for NULL.
type Col[T any] struct {
	table, name string
}

// NewCol describes column name of table. Generated code calls it; use it by
// hand for CTE columns or tables nock did not generate.
func NewCol[T any](table, name string) Col[T] { return Col[T]{table: table, name: name} }

// TableName returns the table the column belongs to.
func (c Col[T]) TableName() string { return c.table }

// ColumnName returns the column's name.
func (c Col[T]) ColumnName() string { return c.name }

func (Col[T]) plainCol() {}

func (c Col[T]) build(b *builder) {
	if !b.bare && c.table != "" {
		b.ident(c.table)
		b.write(".")
	}
	b.ident(c.name)
}

func (c Col[T]) cmp(op string, v T) Expr { return binary{l: c, op: op, r: param{v}} }

// Eq is c = v.
func (c Col[T]) Eq(v T) Expr { return c.cmp("=", v) }

// Neq is c <> v.
func (c Col[T]) Neq(v T) Expr { return c.cmp("<>", v) }

// Gt is c > v.
func (c Col[T]) Gt(v T) Expr { return c.cmp(">", v) }

// Gte is c >= v.
func (c Col[T]) Gte(v T) Expr { return c.cmp(">=", v) }

// Lt is c < v.
func (c Col[T]) Lt(v T) Expr { return c.cmp("<", v) }

// Lte is c <= v.
func (c Col[T]) Lte(v T) Expr { return c.cmp("<=", v) }

// Like is c LIKE pattern.
func (c Col[T]) Like(pattern string) Expr { return binary{l: c, op: "LIKE", r: param{pattern}} }

// ILike is a case-insensitive LIKE: ILIKE on Postgres, LIKE on SQLite (whose
// LIKE ignores ASCII case).
func (c Col[T]) ILike(pattern string) Expr { return ilike{l: c, r: param{pattern}} }

// In is c IN (vs...). An empty list matches nothing.
func (c Col[T]) In(vs ...T) Expr { return inList{l: c, vals: toAny(vs)} }

// NotIn is c NOT IN (vs...). An empty list matches everything.
func (c Col[T]) NotIn(vs ...T) Expr { return inList{l: c, not: true, vals: toAny(vs)} }

// InQuery is c IN (subquery).
func (c Col[T]) InQuery(q *SelectQuery) Expr { return inQuery{l: c, q: q} }

// IsNull is c IS NULL.
func (c Col[T]) IsNull() Expr { return postfix{e: c, op: "IS NULL"} }

// IsNotNull is c IS NOT NULL.
func (c Col[T]) IsNotNull() Expr { return postfix{e: c, op: "IS NOT NULL"} }

// EqCol is c = other, for join conditions.
func (c Col[T]) EqCol(other Col[T]) Expr { return binary{l: c, op: "=", r: other} }

// Asc orders by c ascending.
func (c Col[T]) Asc() Order { return Asc(c) }

// Desc orders by c descending.
func (c Col[T]) Desc() Order { return Desc(c) }

// As names c in a select list.
func (c Col[T]) As(name string) Expr { return alias{e: c, name: name} }

// Set assigns v to c in an Insert or Update.
func (c Col[T]) Set(v T) Assignment { return Assignment{col: c, val: param{v}} }

// SetNull assigns NULL to c.
func (c Col[T]) SetNull() Assignment { return Assignment{col: c, val: param{nil}} }

// SetExpr assigns an expression to c, such as Raw("? + 1", c) or Excluded(c).
func (c Col[T]) SetExpr(e Expr) Assignment { return Assignment{col: c, val: e} }

// SetOptional assigns o to c when o is set and is left out when it is not.
func (c Col[T]) SetOptional(o Optional[T]) Assignment {
	if !o.IsSet() {
		return Assignment{}
	}
	return Assignment{col: c, val: param{o.arg()}}
}

func toAny[T any](vs []T) []any {
	out := make([]any, len(vs))
	for i, v := range vs {
		out[i] = v
	}
	return out
}

// Assignment is column = value in an INSERT, UPDATE, or DO UPDATE SET. The
// zero Assignment (an unset Optional) is skipped.
type Assignment struct {
	col Column
	val Expr
}

// Assigner is implemented by generated New and Patch structs.
type Assigner interface {
	Assignments() []Assignment
}

type excluded struct{ c Column }

func (e excluded) build(b *builder) {
	b.write("excluded.")
	b.ident(e.c.ColumnName())
}

// Excluded is the value an upsert tried to insert into c: excluded."c".
func Excluded(c Column) Expr { return excluded{c} }
