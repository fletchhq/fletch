package nock

import (
	"context"
	"math"
	"strings"
)

type aggregate struct {
	name     string
	distinct bool
	e        Expr
}

func (a aggregate) build(b *builder) {
	b.write(a.name + "(")
	if a.distinct {
		b.write("DISTINCT ")
	}
	if a.e == nil {
		b.write("*")
	} else {
		a.e.build(b)
	}
	b.write(")")
}

// CountAll is COUNT(*).
func CountAll() Expr { return aggregate{name: "COUNT"} }

// CountCol is COUNT(e): the rows where e is not NULL.
func CountCol(e Expr) Expr { return aggregate{name: "COUNT", e: e} }

// CountDistinct is COUNT(DISTINCT e).
func CountDistinct(e Expr) Expr { return aggregate{name: "COUNT", distinct: true, e: e} }

// Sum is SUM(e). It is NULL over no rows; scan it into a pointer or wrap it
// in Coalesce.
func Sum(e Expr) Expr { return aggregate{name: "SUM", e: e} }

// Avg is AVG(e), NULL over no rows.
func Avg(e Expr) Expr { return aggregate{name: "AVG", e: e} }

// Min is MIN(e), NULL over no rows. SQLite returns MIN of a timestamp
// column as text; scan it into time.Time, Time, or NullTime, which read it.
func Min(e Expr) Expr { return aggregate{name: "MIN", e: e} }

// Max is MAX(e); see Min.
func Max(e Expr) Expr { return aggregate{name: "MAX", e: e} }

type coalesce struct{ es []Expr }

func (c coalesce) build(b *builder) {
	b.write("COALESCE(")
	b.list(c.es)
	b.write(")")
}

// Coalesce is COALESCE(es...). A value that is not an Expr is bound as a
// parameter: Coalesce(Sum(Orders.Total), 0).
func Coalesce(es ...any) Expr {
	out := make([]Expr, len(es))
	for i, v := range es {
		if e, ok := v.(Expr); ok {
			out[i] = e
		} else {
			out[i] = param{v}
		}
	}
	return coalesce{out}
}

// CountQuery returns a statement that counts the rows q yields, ignoring
// its ORDER BY, LIMIT, OFFSET, and row locks. A query with DISTINCT, GROUP BY,
// HAVING, or with an aggregate, Raw, or other computed column, is counted as a
// subquery, so the result is the number of rows or groups it returns.
func (q *SelectQuery) CountQuery() *SelectQuery {
	inner := *q
	inner.orderBy, inner.limit, inner.offset = nil, -1, 0
	inner.forUpdate, inner.skipLocked = false, false
	if !inner.distinct && len(inner.groupBy) == 0 && len(inner.having) == 0 && plainProjection(inner.cols) {
		inner.cols = []Expr{CountAll()}
		return &inner
	}
	inner.ctes = nil
	out := Select(CountAll()).From(subquery{q: &inner, name: "nock_count"})
	out.ctes = q.ctes
	return out
}

type plainCol interface{ plainCol() }

// plainProjection reports whether cols are all bare columns (or *), so
// replacing them with COUNT(*) cannot change the number of rows.
func plainProjection(cols []Expr) bool {
	for _, c := range cols {
		if _, ok := c.(plainCol); !ok {
			return false
		}
	}
	return true
}

type subquery struct {
	q    *SelectQuery
	name string
}

func (s subquery) TableName() string { return s.name }

func (s subquery) build(b *builder) {
	s.q.build(b)
	b.write(" AS ")
	b.ident(s.name)
}

// Count runs q.CountQuery() and returns the count.
func Count(ctx context.Context, ex Executor, q *SelectQuery) (int64, error) {
	return Scalar[int64](ctx, ex, q.CountQuery())
}

// EscapeLike escapes \, %, and _ in s with a backslash, so s matches itself
// in a LIKE pattern that declares ESCAPE '\'. Contains, HasPrefix, HasSuffix,
// and their Fold forms call it for you.
func EscapeLike(s string) string {
	if !strings.ContainsAny(s, `\%_`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '\\', '%', '_':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

type likeEscaped struct {
	l       Expr
	pattern string
	fold    bool
}

func (e likeEscaped) build(b *builder) {
	switch {
	case !e.fold:
		e.l.build(b)
		b.write(" LIKE ")
		param{e.pattern}.build(b)
	case b.d == Postgres:
		e.l.build(b)
		b.write(" ILIKE ")
		param{e.pattern}.build(b)
	default:
		b.write("LOWER(")
		e.l.build(b)
		b.write(") LIKE LOWER(")
		param{e.pattern}.build(b)
		b.write(")")
	}
	b.write(` ESCAPE '\'`)
}

// Contains matches values that contain s literally: % and _ in s are not
// wildcards. It is case-sensitive on Postgres; SQLite's LIKE ignores ASCII
// case unless PRAGMA case_sensitive_like is on.
func (c Col[T]) Contains(s string) Expr { return likeEscaped{l: c, pattern: "%" + EscapeLike(s) + "%"} }

// HasPrefix matches values that start with s literally; see Contains.
func (c Col[T]) HasPrefix(s string) Expr { return likeEscaped{l: c, pattern: EscapeLike(s) + "%"} }

// HasSuffix matches values that end with s literally; see Contains.
func (c Col[T]) HasSuffix(s string) Expr { return likeEscaped{l: c, pattern: "%" + EscapeLike(s)} }

// ContainsFold is Contains ignoring case: ILIKE on Postgres, LOWER(c) LIKE
// LOWER(?) on SQLite.
func (c Col[T]) ContainsFold(s string) Expr {
	return likeEscaped{l: c, pattern: "%" + EscapeLike(s) + "%", fold: true}
}

// HasPrefixFold is HasPrefix ignoring case; see ContainsFold.
func (c Col[T]) HasPrefixFold(s string) Expr {
	return likeEscaped{l: c, pattern: EscapeLike(s) + "%", fold: true}
}

// HasSuffixFold is HasSuffix ignoring case; see ContainsFold.
func (c Col[T]) HasSuffixFold(s string) Expr {
	return likeEscaped{l: c, pattern: "%" + EscapeLike(s), fold: true}
}

// Page sizes Page and Paginate use when the caller passes nothing usable.
const (
	DefaultPerPage = 20
	MaxPerPage     = 100
)

// ClampPage returns the page and page size Page uses: page at least 1,
// perPage DefaultPerPage when it is below 1, and at most MaxPerPage.
func ClampPage(page, perPage int) (int, int) {
	if page < 1 {
		page = 1
	}
	switch {
	case perPage < 1:
		perPage = DefaultPerPage
	case perPage > MaxPerPage:
		perPage = MaxPerPage
	}
	return page, perPage
}

// Page sets LIMIT and OFFSET for the 1-based page of perPage rows, after
// ClampPage. Give the query an ORDER BY, or pages may overlap.
func (q *SelectQuery) Page(page, perPage int) *SelectQuery {
	page, perPage = ClampPage(page, perPage)
	offset := math.MaxInt
	if page-1 <= math.MaxInt/perPage {
		offset = (page - 1) * perPage
	}
	return q.Limit(perPage).Offset(offset)
}

// PageMeta describes one page of a result.
type PageMeta struct {
	Page       int   `json:"page"`
	PerPage    int   `json:"per_page"`
	Total      int64 `json:"total"`
	TotalPages int   `json:"total_pages"`
	HasPrev    bool  `json:"has_prev"`
	HasNext    bool  `json:"has_next"`
}

// NewPageMeta computes the metadata of page (after ClampPage) of total rows.
func NewPageMeta(page, perPage int, total int64) PageMeta {
	page, perPage = ClampPage(page, perPage)
	pages64 := total / int64(perPage)
	if total%int64(perPage) != 0 {
		pages64++
	}
	pages := int(pages64)
	return PageMeta{
		Page:       page,
		PerPage:    perPage,
		Total:      total,
		TotalPages: pages,
		HasPrev:    page > 1,
		HasNext:    int64(page) < pages64,
	}
}

// PageResult is one page of rows with its metadata. Items is empty, not
// nil, past the last page.
type PageResult[T any] struct {
	Items []T `json:"items"`
	PageMeta
}

// Paginate counts the rows q yields and fetches one page of them, scanned
// like All. The two statements are separate, so run it in ReadOnlyTx when
// the count must match the rows exactly.
func Paginate[T any](ctx context.Context, ex Executor, q *SelectQuery, page, perPage int) (PageResult[T], error) {
	total, err := Count(ctx, ex, q)
	if err != nil {
		return PageResult[T]{}, err
	}
	meta := NewPageMeta(page, perPage, total)
	if total == 0 || int64(meta.Page) > int64(meta.TotalPages) {
		return PageResult[T]{Items: []T{}, PageMeta: meta}, nil
	}
	paged := *q
	items, err := All[T](ctx, ex, paged.Page(meta.Page, meta.PerPage))
	if err != nil {
		return PageResult[T]{}, err
	}
	if items == nil {
		items = []T{}
	}
	return PageResult[T]{Items: items, PageMeta: meta}, nil
}

// SortMap allow-lists the keys a client may sort by, such as the sort
// query parameter, mapping each to a column or expression. Keys that are not
// in the map never reach SQL.
type SortMap map[string]Expr

// Orders reads param as comma-separated keys, each with an optional leading
// - for descending (JSON:API style: "-created_at,title"). Unknown and
// repeated keys are skipped. It returns fallback when no key is usable.
func (m SortMap) Orders(param string, fallback ...Order) []Order {
	var out []Order
	seen := map[string]bool{}
	for _, key := range strings.Split(param, ",") {
		key = strings.TrimSpace(key)
		desc := strings.HasPrefix(key, "-")
		key = strings.TrimPrefix(key, "-")
		e, ok := m[key]
		if !ok || seen[key] {
			continue
		}
		seen[key] = true
		if desc {
			out = append(out, Desc(e))
		} else {
			out = append(out, Asc(e))
		}
	}
	if len(out) == 0 {
		return fallback
	}
	return out
}
