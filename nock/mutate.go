package nock

import (
	"errors"
	"fmt"
)

func liveAssignments(as []Assignment) []Assignment {
	out := make([]Assignment, 0, len(as))
	for _, a := range as {
		if a.col != nil {
			out = append(out, a)
		}
	}
	return out
}

func buildSet(b *builder, as []Assignment) {
	for i, a := range as {
		if i > 0 {
			b.write(", ")
		}
		b.ident(a.col.ColumnName())
		b.write(" = ")
		a.val.build(b)
	}
}

func buildReturning(b *builder, es []Expr) {
	if len(es) == 0 {
		return
	}
	b.write(" RETURNING ")
	bare := b.bare
	b.bare = true
	b.list(es)
	b.bare = bare
}

// InsertQuery is an INSERT statement.
type InsertQuery struct {
	ctes      []cte
	table     TableRef
	cols      []string
	rows      [][]Expr
	err       error
	conflict  *ConflictClause
	returning []Expr
}

// Insert starts an INSERT into t. Add rows with Values or Row.
func Insert(t TableRef) *InsertQuery { return &InsertQuery{table: t} }

// Values adds one row. Every row must set the same columns in the same
// order; unset Optional assignments are dropped first.
func (q *InsertQuery) Values(as ...Assignment) *InsertQuery {
	as = liveAssignments(as)
	cols := make([]string, len(as))
	vals := make([]Expr, len(as))
	for i, a := range as {
		cols[i], vals[i] = a.col.ColumnName(), a.val
	}
	if len(q.rows) == 0 {
		q.cols = cols
	} else if !sameStrings(q.cols, cols) {
		q.err = fmt.Errorf("nock: insert row %d sets columns %v, but row 1 sets %v", len(q.rows)+1, cols, q.cols)
	}
	q.rows = append(q.rows, vals)
	return q
}

// Row adds one row from a generated New struct.
func (q *InsertQuery) Row(r Assigner) *InsertQuery { return q.Values(r.Assignments()...) }

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ConflictClause is the ON CONFLICT part of an upsert.
type ConflictClause struct {
	q       *InsertQuery
	target  []Column
	nothing bool
	set     []Assignment
}

// OnConflict starts an upsert on the unique columns target.
func (q *InsertQuery) OnConflict(target ...Column) *ConflictClause {
	q.conflict = &ConflictClause{q: q, target: target}
	return q.conflict
}

// DoNothing skips conflicting rows.
func (c *ConflictClause) DoNothing() *InsertQuery { c.nothing = true; return c.q }

// DoUpdate updates conflicting rows; use Excluded(col) for the new value.
func (c *ConflictClause) DoUpdate(as ...Assignment) *InsertQuery {
	c.set = liveAssignments(as)
	return c.q
}

// Returning adds RETURNING.
func (q *InsertQuery) Returning(es ...Expr) *InsertQuery {
	q.returning = append(q.returning, es...)
	return q
}

// ToSQL renders the statement.
func (q *InsertQuery) ToSQL(d Dialect) (string, []any, error) {
	if q.err != nil {
		return "", nil, q.err
	}
	if q.table == nil {
		return "", nil, errNoTable
	}
	if len(q.rows) == 0 {
		return "", nil, errors.New("nock: insert has no rows")
	}
	if len(q.cols) == 0 && len(q.rows) > 1 {
		return "", nil, errors.New("nock: a multi-row insert must set at least one column")
	}
	if c := q.conflict; c != nil && !c.nothing && len(c.set) == 0 {
		return "", nil, errors.New("nock: OnConflict needs DoNothing or DoUpdate with at least one assignment")
	}
	return renderStmt(d, q.buildBody)
}

func (q *InsertQuery) buildBody(b *builder) {
	buildCTEs(b, q.ctes)
	b.write("INSERT INTO ")
	b.ident(q.table.TableName())
	if len(q.cols) == 0 {
		b.write(" DEFAULT VALUES")
	} else {
		b.write(" (")
		for i, c := range q.cols {
			if i > 0 {
				b.write(", ")
			}
			b.ident(c)
		}
		b.write(") VALUES ")
		for i, row := range q.rows {
			if i > 0 {
				b.write(", ")
			}
			b.write("(")
			b.list(row)
			b.write(")")
		}
	}
	if c := q.conflict; c != nil {
		b.write(" ON CONFLICT")
		if len(c.target) > 0 {
			b.write(" (")
			for i, t := range c.target {
				if i > 0 {
					b.write(", ")
				}
				b.ident(t.ColumnName())
			}
			b.write(")")
		}
		if c.nothing {
			b.write(" DO NOTHING")
		} else {
			b.write(" DO UPDATE SET ")
			buildSet(b, c.set)
		}
	}
	buildReturning(b, q.returning)
}

// UpdateQuery is an UPDATE statement.
type UpdateQuery struct {
	ctes      []cte
	table     TableRef
	set       []Assignment
	where     []Expr
	scope     []Expr
	unscoped  bool
	returning []Expr
}

// Update starts an UPDATE of t.
func Update(t TableRef) *UpdateQuery { return &UpdateQuery{table: t} }

// Set adds assignments; unset Optional assignments are dropped.
func (q *UpdateQuery) Set(as ...Assignment) *UpdateQuery {
	q.set = append(q.set, liveAssignments(as)...)
	return q
}

// Patch adds the set fields of a generated Patch struct.
func (q *UpdateQuery) Patch(p Assigner) *UpdateQuery { return q.Set(p.Assignments()...) }

// Where adds conditions, joined with AND.
func (q *UpdateQuery) Where(es ...Expr) *UpdateQuery { q.where = append(q.where, es...); return q }

// AllowUnscoped lets the statement run with no Where condition.
func (q *UpdateQuery) AllowUnscoped() *UpdateQuery { q.unscoped = true; return q }

// Returning adds RETURNING.
func (q *UpdateQuery) Returning(es ...Expr) *UpdateQuery {
	q.returning = append(q.returning, es...)
	return q
}

// ToSQL renders the statement. It returns ErrUnscopedMutation when there is
// no Where condition and AllowUnscoped was not called.
func (q *UpdateQuery) ToSQL(d Dialect) (string, []any, error) {
	if q.table == nil {
		return "", nil, errNoTable
	}
	if len(q.set) == 0 {
		return "", nil, errors.New("nock: update sets no columns")
	}
	if len(nonEmpty(q.where)) == 0 && !q.unscoped {
		return "", nil, ErrUnscopedMutation
	}
	return renderStmt(d, func(b *builder) {
		buildCTEs(b, q.ctes)
		b.write("UPDATE ")
		b.ident(q.table.TableName())
		b.write(" SET ")
		buildSet(b, q.set)
		buildWhere(b, " WHERE ", append(append([]Expr(nil), q.where...), q.scope...))
		buildReturning(b, q.returning)
	})
}

// DeleteQuery is a DELETE statement.
type DeleteQuery struct {
	ctes      []cte
	table     TableRef
	where     []Expr
	unscoped  bool
	returning []Expr
}

// Delete starts a DELETE from t.
func Delete(t TableRef) *DeleteQuery { return &DeleteQuery{table: t} }

// Where adds conditions, joined with AND.
func (q *DeleteQuery) Where(es ...Expr) *DeleteQuery { q.where = append(q.where, es...); return q }

// AllowUnscoped lets the statement run with no Where condition.
func (q *DeleteQuery) AllowUnscoped() *DeleteQuery { q.unscoped = true; return q }

// Returning adds RETURNING.
func (q *DeleteQuery) Returning(es ...Expr) *DeleteQuery {
	q.returning = append(q.returning, es...)
	return q
}

// ToSQL renders the statement. It returns ErrUnscopedMutation when there is
// no Where condition and AllowUnscoped was not called.
func (q *DeleteQuery) ToSQL(d Dialect) (string, []any, error) {
	if q.table == nil {
		return "", nil, errNoTable
	}
	if len(nonEmpty(q.where)) == 0 && !q.unscoped {
		return "", nil, ErrUnscopedMutation
	}
	return renderStmt(d, func(b *builder) {
		buildCTEs(b, q.ctes)
		b.write("DELETE FROM ")
		b.ident(q.table.TableName())
		buildWhere(b, " WHERE ", q.where)
		buildReturning(b, q.returning)
	})
}
