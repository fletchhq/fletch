package nock

import (
	"errors"
	"strconv"
)

type cte struct {
	name string
	q    Query
}

// WithClause holds common table expressions for the statement that follows.
type WithClause struct{ ctes []cte }

// With starts a statement with a common table expression. Refer to it with
// T(name) and NewCol[T](name, "column").
func With(name string, q Query) *WithClause { return &WithClause{ctes: []cte{{name, q}}} }

// With adds another common table expression.
func (w *WithClause) With(name string, q Query) *WithClause {
	w.ctes = append(w.ctes, cte{name, q})
	return w
}

// Select starts the main SELECT of the WITH statement.
func (w *WithClause) Select(cols ...Expr) *SelectQuery {
	q := Select(cols...)
	q.ctes = w.ctes
	return q
}

// Update starts the main UPDATE of the WITH statement.
func (w *WithClause) Update(t TableRef) *UpdateQuery {
	q := Update(t)
	q.ctes = w.ctes
	return q
}

// Delete starts the main DELETE of the WITH statement.
func (w *WithClause) Delete(t TableRef) *DeleteQuery {
	q := Delete(t)
	q.ctes = w.ctes
	return q
}

// Insert starts the main INSERT of the WITH statement.
func (w *WithClause) Insert(t TableRef) *InsertQuery {
	q := Insert(t)
	q.ctes = w.ctes
	return q
}

func buildCTEs(b *builder, ctes []cte) {
	if len(ctes) == 0 {
		return
	}
	b.write("WITH ")
	for i, c := range ctes {
		if i > 0 {
			b.write(", ")
		}
		b.ident(c.name)
		b.write(" AS (")
		if e, ok := c.q.(Expr); ok {
			if s, ok := e.(*SelectQuery); ok {
				s.buildBody(b)
			} else {
				e.build(b)
			}
		} else {
			b.fail(errors.New("nock: a CTE must be a nock query or Raw"))
		}
		b.write(")")
	}
	b.write(" ")
}

type join struct {
	kind string
	t    TableRef
	on   Expr
}

// SelectQuery is a SELECT statement. As an Expr it is a parenthesized
// subquery.
type SelectQuery struct {
	ctes       []cte
	distinct   bool
	cols       []Expr
	from       TableRef
	joins      []join
	where      []Expr
	groupBy    []Expr
	having     []Expr
	orderBy    []Order
	limit      int
	offset     int
	forUpdate  bool
	skipLocked bool
}

// Select starts a SELECT of cols, or of * when cols is empty.
func Select(cols ...Expr) *SelectQuery { return &SelectQuery{cols: cols, limit: -1} }

// Distinct makes it SELECT DISTINCT.
func (q *SelectQuery) Distinct() *SelectQuery { q.distinct = true; return q }

// From sets the table.
func (q *SelectQuery) From(t TableRef) *SelectQuery { q.from = t; return q }

// Join adds an INNER JOIN.
func (q *SelectQuery) Join(t TableRef, on Expr) *SelectQuery { return q.addJoin("JOIN", t, on) }

// LeftJoin adds a LEFT JOIN.
func (q *SelectQuery) LeftJoin(t TableRef, on Expr) *SelectQuery {
	return q.addJoin("LEFT JOIN", t, on)
}

// RightJoin adds a RIGHT JOIN (SQLite 3.39 or later).
func (q *SelectQuery) RightJoin(t TableRef, on Expr) *SelectQuery {
	return q.addJoin("RIGHT JOIN", t, on)
}

func (q *SelectQuery) addJoin(kind string, t TableRef, on Expr) *SelectQuery {
	q.joins = append(q.joins, join{kind, t, on})
	return q
}

// Where adds conditions, joined with AND to any already added.
func (q *SelectQuery) Where(es ...Expr) *SelectQuery { q.where = append(q.where, es...); return q }

// GroupBy sets GROUP BY.
func (q *SelectQuery) GroupBy(es ...Expr) *SelectQuery {
	q.groupBy = append(q.groupBy, es...)
	return q
}

// Having adds HAVING conditions, joined with AND.
func (q *SelectQuery) Having(es ...Expr) *SelectQuery { q.having = append(q.having, es...); return q }

// OrderBy adds ORDER BY terms.
func (q *SelectQuery) OrderBy(os ...Order) *SelectQuery {
	q.orderBy = append(q.orderBy, os...)
	return q
}

// Limit sets LIMIT n.
func (q *SelectQuery) Limit(n int) *SelectQuery { q.limit = n; return q }

// Offset sets OFFSET n.
func (q *SelectQuery) Offset(n int) *SelectQuery { q.offset = n; return q }

// ForUpdate adds FOR UPDATE on Postgres. SQLite has no row locks (a write
// transaction locks the database), so it is left out there.
func (q *SelectQuery) ForUpdate() *SelectQuery { q.forUpdate = true; return q }

// SkipLocked adds FOR UPDATE SKIP LOCKED on Postgres; see ForUpdate.
func (q *SelectQuery) SkipLocked() *SelectQuery {
	q.forUpdate, q.skipLocked = true, true
	return q
}

// ToSQL renders the statement.
func (q *SelectQuery) ToSQL(d Dialect) (string, []any, error) {
	return renderStmt(d, q.buildBody)
}

func renderStmt(d Dialect, fn func(*builder)) (string, []any, error) {
	return render(d, exprFunc(fn))
}

type exprFunc func(*builder)

func (f exprFunc) build(b *builder) { f(b) }

func (q *SelectQuery) build(b *builder) {
	b.write("(")
	q.buildBody(b)
	b.write(")")
}

func (q *SelectQuery) buildBody(b *builder) {
	bare := b.bare
	b.bare = false
	defer func() { b.bare = bare }()

	buildCTEs(b, q.ctes)
	b.write("SELECT ")
	if q.distinct {
		b.write("DISTINCT ")
	}
	if len(q.cols) == 0 {
		b.write("*")
	} else {
		b.list(q.cols)
	}
	if q.from != nil {
		b.write(" FROM ")
		if s, ok := q.from.(subquery); ok {
			s.build(b)
		} else {
			b.ident(q.from.TableName())
		}
	}
	for _, j := range q.joins {
		b.write(" " + j.kind + " ")
		b.ident(j.t.TableName())
		b.write(" ON ")
		j.on.build(b)
	}
	buildWhere(b, " WHERE ", q.where)
	if len(q.groupBy) > 0 {
		b.write(" GROUP BY ")
		b.list(q.groupBy)
	}
	buildWhere(b, " HAVING ", q.having)
	for i, o := range q.orderBy {
		if i == 0 {
			b.write(" ORDER BY ")
		} else {
			b.write(", ")
		}
		o.build(b)
	}
	if q.limit >= 0 {
		b.write(" LIMIT " + strconv.Itoa(q.limit))
	}
	if q.offset > 0 {
		if q.limit < 0 && b.d == SQLite {
			b.write(" LIMIT -1")
		}
		b.write(" OFFSET " + strconv.Itoa(q.offset))
	}
	if q.forUpdate && b.d == Postgres {
		b.write(" FOR UPDATE")
		if q.skipLocked {
			b.write(" SKIP LOCKED")
		}
	}
}

// buildWhere writes the AND of es after kw and reports whether anything was
// written.
func buildWhere(b *builder, kw string, es []Expr) bool {
	es = nonEmpty(es)
	if len(es) == 0 {
		return false
	}
	b.write(kw)
	if len(es) == 1 {
		es[0].build(b)
		return true
	}
	for i, e := range es {
		if i > 0 {
			b.write(" AND ")
		}
		if _, raw := e.(*RawExpr); raw {
			b.write("(")
			e.build(b)
			b.write(")")
			continue
		}
		e.build(b)
	}
	return true
}
