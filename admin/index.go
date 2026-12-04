package admin

import (
	"context"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/nock"
)

const maxSortKeys = 3

// indexQuery is the index state the URL carries:
// ?q=…&sort=-placed_at,number&page=2&per=50.
type indexQuery struct {
	search string
	sort   []SortKey
	page   int
	per    int
}

func parseIndexQuery(v url.Values) indexQuery {
	q := indexQuery{search: strings.TrimSpace(v.Get("q"))}
	for _, k := range strings.Split(v.Get("sort"), ",") {
		k = strings.TrimSpace(k)
		desc := strings.HasPrefix(k, "-")
		if k = strings.TrimPrefix(k, "-"); k != "" {
			q.sort = append(q.sort, SortKey{Key: k, Desc: desc})
		}
	}
	q.page, _ = strconv.Atoi(v.Get("page"))
	q.per, _ = strconv.Atoi(v.Get("per"))
	return q
}

func (q indexQuery) values(defaultPer int) string {
	v := url.Values{}
	if q.search != "" {
		v.Set("q", q.search)
	}
	if len(q.sort) > 0 {
		parts := make([]string, len(q.sort))
		for i, s := range q.sort {
			parts[i] = s.Key
			if s.Desc {
				parts[i] = "-" + s.Key
			}
		}
		v.Set("sort", strings.Join(parts, ","))
	}
	if q.page > 1 {
		v.Set("page", strconv.Itoa(q.page))
	}
	if q.per > 0 && q.per != defaultPer {
		v.Set("per", strconv.Itoa(q.per))
	}
	return v.Encode()
}

// toggleSort applies a click on column key: alone it replaces the sort and
// flips the direction of an already sorted key; with add it appends the
// key, flips it, or removes it after descending.
func (q *indexQuery) toggleSort(key string, add bool) {
	i := slices.IndexFunc(q.sort, func(s SortKey) bool { return s.Key == key })
	if !add {
		if i >= 0 && len(q.sort) == 1 {
			q.sort = []SortKey{{Key: key, Desc: !q.sort[i].Desc}}
		} else {
			q.sort = []SortKey{{Key: key}}
		}
		return
	}
	switch {
	case i < 0:
		q.sort = append(q.sort, SortKey{Key: key})
		if len(q.sort) > maxSortKeys {
			q.sort = q.sort[len(q.sort)-maxSortKeys:]
		}
	case !q.sort[i].Desc:
		q.sort[i].Desc = true
	default:
		q.sort = slices.Delete(q.sort, i, i+1)
	}
}

type indexResult struct {
	data views.IndexData
	q    indexQuery
	url  string
}

func (rt *resRT[T, ID]) index(ctx context.Context, q indexQuery) indexResult {
	m := &rt.m
	var cols []FieldDef[T]
	sortable := map[string]FieldDef[T]{}
	var searchable []FieldDef[T]
	for _, f := range rt.r.fields {
		fm := f.meta()
		if !rt.canSee(ctx, f) {
			continue
		}
		if fm.searchable && !fm.sensitive {
			searchable = append(searchable, f)
		}
		if !fm.onIndex {
			continue
		}
		cols = append(cols, f)
		if fm.sortable {
			sortable[fm.name] = f
		}
	}

	var keys []SortKey
	for _, s := range q.sort {
		if _, ok := sortable[s.Key]; ok && !slices.ContainsFunc(keys, func(k SortKey) bool { return k.Key == s.Key }) && len(keys) < maxSortKeys {
			keys = append(keys, s)
		}
	}
	q.sort = keys
	effective := keys
	if len(effective) == 0 && m.defaultSort != "" {
		if _, ok := sortable[m.defaultSort]; ok {
			effective = []SortKey{{Key: m.defaultSort, Desc: m.defaultDesc}}
		}
	}
	if !slices.Contains(m.perChoices, q.per) {
		q.per = m.perPage
	}
	q.page = max(q.page, 1)
	if len(searchable) == 0 {
		q.search = ""
	}
	if len([]rune(q.search)) > 200 {
		q.search = string([]rune(q.search)[:200])
	}

	lq := ListQuery{Search: q.search, Sort: effective, Page: q.page, PerPage: q.per, sortExprs: map[string]nock.Expr{}}
	for name, f := range sortable {
		if e := f.sortExpr(); e != nil {
			lq.sortExprs[name] = e
		}
	}
	if q.search != "" {
		var ors []nock.Expr
		for _, f := range searchable {
			if e := f.searchExpr(q.search); e != nil {
				ors = append(ors, e)
			}
		}
		if len(ors) > 0 {
			lq.Where = append(lq.Where, nock.Or(ors...))
		}
	}

	d := views.IndexData{
		Title:             m.plural,
		Singular:          m.singular,
		Search:            q.search,
		Searchable:        len(searchable) > 0,
		SearchPlaceholder: "Search " + strings.ToLower(m.plural) + "…",
		Page:              q.page,
	}
	if rt.writer != nil && rt.p.can(ctx, rt.perm("create")) {
		d.CreateURL, d.CreateLabel = rt.basePath()+"/new", "Create "+m.singular
	}
	order := map[string]int{}
	for i, s := range effective {
		order[s.Key] = i + 1
	}
	for _, f := range cols {
		fm := f.meta()
		c := views.Column{Key: fm.name, Label: fm.displayLabel(), Sortable: fm.sortable, Numeric: fm.kind == kindMoney || fm.kind == kindNumber}
		if i, ok := order[fm.name]; ok {
			c.Dir = "asc"
			if effective[i-1].Desc {
				c.Dir = "desc"
			}
			if len(effective) > 1 {
				c.Order = strconv.Itoa(i)
			}
		}
		d.Columns = append(d.Columns, c)
	}
	for _, per := range m.perChoices {
		d.PerPage = append(d.PerPage, views.PerChoice{N: per, Selected: per == q.per})
	}

	page, err := rt.r.repo.List(ctx, lq)
	if err != nil {
		slog.ErrorContext(ctx, "admin: list failed", "resource", m.slug, "err", err)
		d.Error = "Could not load " + strings.ToLower(m.plural) + ". Try again."
		d.PageText = strconv.Itoa(q.page)
		return indexResult{data: d, q: q, url: rt.indexURL(q)}
	}
	env := rt.env(false)
	for i := range page.Items {
		row := &page.Items[i]
		r := views.Row{ID: rt.formatID(rt.r.key(row)), Href: rt.rowPath(rt.r.key(row))}
		for _, f := range cols {
			r.Cells = append(r.Cells, f.cell(ctx, env, row))
		}
		d.Rows = append(d.Rows, r)
	}
	pm := page.PageMeta
	d.HasPrev, d.HasNext = q.page > 1, pm.HasNext
	d.Total = groupDigits(strconv.FormatInt(pm.Total, 10))
	d.Pages = pm.TotalPages
	d.PageText = strconv.Itoa(q.page) + " / " + strconv.Itoa(max(pm.TotalPages, 1))
	if len(page.Items) > 0 {
		from := int64(q.page-1)*int64(q.per) + 1
		to := from + int64(len(page.Items)) - 1
		d.RangeText = "Showing " + groupDigits(strconv.FormatInt(from, 10)) + "–" + groupDigits(strconv.FormatInt(to, 10)) + " of " + d.Total
	}
	switch {
	case q.search != "":
		d.EmptyText = "No " + strings.ToLower(m.plural) + " match “" + q.search + "”."
	case q.page > 1 && pm.Total > 0:
		d.EmptyText = "This page is past the last one."
	default:
		d.EmptyText = "No " + strings.ToLower(m.plural) + " yet."
	}
	return indexResult{data: d, q: q, url: rt.indexURL(q)}
}

func (rt *resRT[T, ID]) indexURL(q indexQuery) string {
	u := rt.basePath()
	if v := q.values(rt.m.perPage); v != "" {
		u += "?" + v
	}
	return u
}
