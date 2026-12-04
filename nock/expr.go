package nock

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Expr is a piece of SQL: a column, a predicate, a subquery, or Raw SQL.
// Only this package implements it; Raw is the escape hatch.
type Expr interface {
	build(b *builder)
}

// Query is anything that renders to a statement: the builders and Raw.
type Query interface {
	ToSQL(d Dialect) (string, []any, error)
}

type builder struct {
	d    Dialect
	sb   strings.Builder
	args []any
	err  error
	// bare renders columns without their table name. RETURNING sets it:
	// the statement has one table, so the qualifier says nothing.
	bare bool
}

func (b *builder) write(s string) { b.sb.WriteString(s) }

func (b *builder) fail(err error) {
	if b.err == nil {
		b.err = err
	}
}

func (b *builder) arg(v any) {
	if e, ok := v.(Expr); ok {
		e.build(b)
		return
	}
	b.placeholder(v)
}

// placeholder binds v and writes its marker: $n on Postgres, ? on SQLite.
func (b *builder) placeholder(v any) {
	b.args = append(b.args, v)
	if b.d == Postgres {
		b.sb.WriteByte('$')
		b.sb.WriteString(strconv.Itoa(len(b.args)))
		return
	}
	b.sb.WriteByte('?')
}

// ident writes name as QuoteIdent does, without building the string.
func (b *builder) ident(name string) {
	b.sb.WriteByte('"')
	for {
		i := strings.IndexByte(name, '"')
		if i < 0 {
			break
		}
		b.sb.WriteString(name[:i+1])
		b.sb.WriteByte('"')
		name = name[i+1:]
	}
	b.sb.WriteString(name)
	b.sb.WriteByte('"')
}

func (b *builder) list(es []Expr) {
	for i, e := range es {
		if i > 0 {
			b.write(", ")
		}
		e.build(b)
	}
}

func (b *builder) finish() (string, []any, error) {
	if b.err != nil {
		return "", nil, b.err
	}
	return b.sb.String(), b.args, nil
}

func render(d Dialect, e Expr) (string, []any, error) {
	if d != Postgres && d != SQLite {
		return "", nil, fmt.Errorf("nock: unknown dialect %q", d)
	}
	b := &builder{d: d}
	b.sb.Grow(128)
	e.build(b)
	return b.finish()
}

// QuoteIdent quotes a table or column name with double quotes, which both
// Postgres and SQLite accept.
func QuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// RawExpr is SQL text with ? placeholders. See Raw.
type RawExpr struct {
	sql  string
	args []any
}

// Raw is inline SQL. Each ? takes the next argument: an Expr (a column, a
// subquery) is inlined, anything else is bound as a parameter and numbered
// $1, $2... on Postgres. Write ?? for a literal ?. A ? inside a quoted
// string or identifier is left alone. Raw is also a Query on its own.
func Raw(sql string, args ...any) *RawExpr { return &RawExpr{sql: sql, args: args} }

func (r *RawExpr) build(b *builder) {
	n := 0
	var quote byte
	s := r.sql
	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			b.sb.WriteByte(c)
			if c == quote {
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"':
			quote = c
			b.sb.WriteByte(c)
		case '?':
			if i+1 < len(s) && s[i+1] == '?' {
				b.sb.WriteByte('?')
				i++
				continue
			}
			if n >= len(r.args) {
				b.fail(fmt.Errorf("nock: raw SQL %q has more placeholders than its %d arguments", s, len(r.args)))
				return
			}
			b.arg(r.args[n])
			n++
		default:
			b.sb.WriteByte(c)
		}
	}
	if n != len(r.args) {
		b.fail(fmt.Errorf("nock: raw SQL %q has %d placeholders for %d arguments", s, n, len(r.args)))
	}
}

// ToSQL renders r as a whole statement.
func (r *RawExpr) ToSQL(d Dialect) (string, []any, error) { return render(d, r) }

type param struct{ v any }

func (p param) build(b *builder) { b.placeholder(p.v) }

type binary struct {
	l  Expr
	op string
	r  Expr
}

func (e binary) build(b *builder) {
	e.l.build(b)
	b.sb.WriteByte(' ')
	b.write(e.op)
	b.sb.WriteByte(' ')
	e.r.build(b)
}

type postfix struct {
	e  Expr
	op string
}

func (e postfix) build(b *builder) {
	e.e.build(b)
	b.write(" " + e.op)
}

type ilike struct{ l, r Expr }

func (e ilike) build(b *builder) {
	e.l.build(b)
	if b.d == Postgres {
		b.write(" ILIKE ")
	} else {
		b.write(" LIKE ")
	}
	e.r.build(b)
}

type inList struct {
	l    Expr
	not  bool
	vals []any
}

func (e inList) build(b *builder) {
	if len(e.vals) == 0 {
		if e.not {
			b.write("1 = 1")
		} else {
			b.write("1 = 0")
		}
		return
	}
	e.l.build(b)
	if e.not {
		b.write(" NOT")
	}
	b.write(" IN (")
	for i, v := range e.vals {
		if i > 0 {
			b.write(", ")
		}
		param{v}.build(b)
	}
	b.write(")")
}

type inQuery struct {
	l Expr
	q *SelectQuery
}

func (e inQuery) build(b *builder) {
	e.l.build(b)
	b.write(" IN ")
	e.q.build(b)
}

type logic struct {
	op string
	es []Expr
}

func (e logic) build(b *builder) {
	es := nonEmpty(e.es)
	if len(es) == 1 {
		es[0].build(b)
		return
	}
	b.write("(")
	for i, x := range es {
		if i > 0 {
			b.write(" " + e.op + " ")
		}
		x.build(b)
	}
	b.write(")")
}

type empty struct{}

func (empty) build(*builder) {}

func isEmpty(e Expr) bool {
	switch x := e.(type) {
	case nil, empty:
		return true
	case logic:
		return len(nonEmpty(x.es)) == 0
	}
	return false
}

func nonEmpty(es []Expr) []Expr {
	i := 0
	for i < len(es) && !isEmpty(es[i]) {
		i++
	}
	if i == len(es) {
		return es
	}
	out := make([]Expr, 0, len(es))
	for _, e := range es {
		if !isEmpty(e) {
			out = append(out, e)
		}
	}
	return out
}

// And joins conditions with AND. Empty conditions (from When) are skipped.
func And(es ...Expr) Expr { return logic{op: "AND", es: es} }

// Or joins conditions with OR. Empty conditions (from When) are skipped.
func Or(es ...Expr) Expr { return logic{op: "OR", es: es} }

type not struct{ e Expr }

func (n not) build(b *builder) {
	b.write("NOT (")
	n.e.build(b)
	b.write(")")
}

// Not negates e.
func Not(e Expr) Expr { return not{e} }

// When returns e when cond is true and an empty condition otherwise, so
// optional filters stay inline: Where(nock.When(q != "", Listings.Title.ContainsFold(q))).
// An empty condition does not count as a Where for the unscoped guard.
func When(cond bool, e Expr) Expr {
	if cond {
		return e
	}
	return empty{}
}

type exists struct{ q *SelectQuery }

func (e exists) build(b *builder) {
	b.write("EXISTS ")
	e.q.build(b)
}

// Exists is EXISTS (subquery).
func Exists(q *SelectQuery) Expr { return exists{q} }

type alias struct {
	e    Expr
	name string
}

func (a alias) build(b *builder) {
	a.e.build(b)
	b.write(" AS ")
	b.ident(a.name)
}

// As names an expression in a select list.
func As(e Expr, name string) Expr { return alias{e, name} }

// Order is one ORDER BY term.
type Order struct {
	e    Expr
	desc bool
}

// Asc orders by e ascending.
func Asc(e Expr) Order { return Order{e: e} }

// Desc orders by e descending.
func Desc(e Expr) Order { return Order{e: e, desc: true} }

func (o Order) build(b *builder) {
	o.e.build(b)
	if o.desc {
		b.write(" DESC")
	} else {
		b.write(" ASC")
	}
}

var errNoTable = errors.New("nock: statement has no table")
