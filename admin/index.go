package admin

import (
	"context"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/nock"
)

const maxSortKeys = 3

// indexQuery is the index state the URL carries:
// ?q=…&sort=-placed_at,number&f.status=paid,shipped&lens=to-fulfill&view=…&page=2&per=50.
type indexQuery struct {
	search  string
	sort    []SortKey
	filters map[string]string
	lens    string
	view    string
	page    int
	per     int
}

func parseIndexQuery(v url.Values) indexQuery {
	q := indexQuery{search: strings.TrimSpace(v.Get("q")), lens: v.Get("lens"), view: v.Get("view")}
	for _, k := range strings.Split(v.Get("sort"), ",") {
		k = strings.TrimSpace(k)
		desc := strings.HasPrefix(k, "-")
		if k = strings.TrimPrefix(k, "-"); k != "" {
			q.sort = append(q.sort, SortKey{Key: k, Desc: desc})
		}
	}
	for k, vs := range v {
		if key, ok := strings.CutPrefix(k, "f."); ok && key != "" && len(vs) > 0 {
			if q.filters == nil {
				q.filters = map[string]string{}
			}
			q.filters[key] = vs[0]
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
	for k, raw := range q.filters {
		v.Set("f."+k, raw)
	}
	if q.lens != "" {
		v.Set("lens", q.lens)
	}
	if q.view != "" {
		v.Set("view", q.view)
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
func (q indexQuery) clone() indexQuery {
	q.sort, q.filters = slices.Clone(q.sort), maps.Clone(q.filters)
	return q
}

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

// indexOpts are what a caller adds to the URL state: a relation manager's
// parent, and the selection of a bulk action.
type indexOpts struct {
	parent   *parentScope
	selected map[string]bool
	all      bool
}

// parentScope narrows a relation manager to one parent row.
type parentScope struct {
	where   []nock.Expr
	ref     *ParentRef
	cols    []string
	perPage int
	// hide is the child's field that holds the parent, which a HasMany
	// manager does not show by default.
	hide string
}

type indexResult struct {
	data views.IndexData
	q    indexQuery
	url  string
}

// prepared is an index request after allow-listing: the repository query,
// the visible columns, and the URL state that survived.
type prepared[T any] struct {
	lq      ListQuery
	q       indexQuery
	cols    []FieldDef[T]
	choices []FieldDef[T]
	lens    *LensDef
	view    *SavedView
	active  map[string]FilterValue
}

// toggleable reports whether f can be a column at all.
func toggleable(fm *fieldMeta) bool {
	if fm.onIndex {
		return true
	}
	switch fm.kind {
	case kindMarkdown, kindTextarea, kindJSON, kindKeyValue:
		return false
	}
	return fm.onDetail
}

func (rt *resRT[T, ID]) lensFor(ctx context.Context, key string) *LensDef {
	for i := range rt.r.lenses {
		l := &rt.r.lenses[i]
		if l.key == key && (l.can == "" || rt.p.can(ctx, l.can)) {
			return l
		}
	}
	return nil
}

func (rt *resRT[T, ID]) filterFor(key string) *filterDef {
	for _, f := range rt.filters {
		if d := f.filterDef(); d.key == key {
			return d
		}
	}
	return nil
}

func (rt *resRT[T, ID]) savedView(ctx context.Context, id string) *SavedView {
	if id == "" || rt.p.state == nil {
		return nil
	}
	vs, err := rt.p.state.SavedViews(ctx, rt.p.id, rt.m.slug, Actor(ctx))
	if err != nil {
		return nil
	}
	for i := range vs {
		if vs[i].ID == id {
			return &vs[i]
		}
	}
	return nil
}

func (rt *resRT[T, ID]) prepare(ctx context.Context, q indexQuery, o indexOpts) prepared[T] {
	m := &rt.m
	var pr prepared[T]
	sortable := map[string]FieldDef[T]{}
	var searchable []FieldDef[T]
	byName := map[string]FieldDef[T]{}
	for _, f := range rt.r.fields {
		fm := f.meta()
		if !rt.canSee(ctx, f) {
			continue
		}
		if fm.searchable && !fm.sensitive {
			searchable = append(searchable, f)
		}
		if !toggleable(fm) {
			continue
		}
		pr.choices = append(pr.choices, f)
		byName[fm.name] = f
		if fm.sortable {
			sortable[fm.name] = f
		}
	}

	if o.parent != nil {
		q.lens, q.view = "", ""
	}
	pr.lens = rt.lensFor(ctx, q.lens)
	if pr.lens == nil {
		q.lens = ""
	}
	pr.view = rt.savedView(ctx, q.view)
	if pr.view == nil {
		q.view = ""
	}

	var colNames []string
	switch {
	case o.parent != nil && len(o.parent.cols) > 0:
		colNames = o.parent.cols
	case pr.lens != nil && len(pr.lens.cols) > 0:
		colNames = pr.lens.cols
	case pr.view != nil && len(pr.view.Columns) > 0:
		colNames = pr.view.Columns
	case o.parent == nil && rt.p.state != nil:
		colNames, _ = rt.p.state.Columns(ctx, rt.p.id, m.slug, Actor(ctx))
	}
	if len(colNames) > 0 {
		for _, n := range colNames {
			if f, ok := byName[n]; ok {
				pr.cols = append(pr.cols, f)
			}
		}
	}
	if len(pr.cols) == 0 {
		for _, f := range pr.choices {
			if f.meta().onIndex && (o.parent == nil || f.meta().name != o.parent.hide) {
				pr.cols = append(pr.cols, f)
			}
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
	if len(effective) == 0 && pr.lens != nil && pr.lens.sort != "" {
		k := strings.TrimPrefix(pr.lens.sort, "-")
		if _, ok := sortable[k]; ok {
			effective = []SortKey{{Key: k, Desc: strings.HasPrefix(pr.lens.sort, "-")}}
		}
	}
	if len(effective) == 0 && m.defaultSort != "" {
		if _, ok := sortable[m.defaultSort]; ok {
			effective = []SortKey{{Key: m.defaultSort, Desc: m.defaultDesc}}
		}
	}
	perPage := m.perPage
	if o.parent != nil && o.parent.perPage > 0 {
		perPage = o.parent.perPage
	}
	if o.parent != nil {
		q.per = perPage
	} else if !slices.Contains(m.perChoices, q.per) {
		q.per = perPage
	}
	q.page = max(q.page, 1)
	if len(searchable) == 0 {
		q.search = ""
	}
	if len([]rune(q.search)) > 200 {
		q.search = string([]rune(q.search)[:200])
	}

	lq := ListQuery{Search: q.search, Sort: effective, Page: q.page, PerPage: q.per, Lens: q.lens, sortExprs: map[string]nock.Expr{}}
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
	if pr.lens != nil {
		lq.Where = append(lq.Where, pr.lens.where...)
	}

	raw := map[string]string{}
	if pr.lens != nil {
		for k, v := range pr.lens.presets {
			raw[k] = v
		}
	}
	kept := map[string]string{}
	for k, v := range q.filters {
		if rt.filterFor(k) != nil && o.parent == nil {
			raw[k] = v
			kept[k] = v
		}
	}
	pr.active = map[string]FilterValue{}
	names := make([]string, 0, len(raw))
	for k := range raw {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		d := rt.filterFor(k)
		if d == nil {
			continue
		}
		fv, ok := d.parse(raw[k])
		if !ok {
			delete(kept, k)
			continue
		}
		if d.expr != nil {
			e, err := d.expr(ctx, fv)
			if err != nil {
				delete(kept, k)
				continue
			}
			if e != nil {
				lq.Where = append(lq.Where, e)
			}
		}
		lq.Filters = append(lq.Filters, fv)
		pr.active[k] = fv
		if _, ok := kept[k]; ok {
			kept[k] = d.format(fv)
		}
	}
	q.filters = nil
	if len(kept) > 0 {
		q.filters = kept
	}
	if rt.trash != nil {
		lq.Trash = trashScopeOf(pr.active)
	}
	if o.parent != nil {
		lq.Where = append(lq.Where, o.parent.where...)
		lq.Parent = o.parent.ref
	}
	pr.lq, pr.q = lq, q
	return pr
}

func (rt *resRT[T, ID]) index(ctx context.Context, q indexQuery, o indexOpts) indexResult {
	m := &rt.m
	pr := rt.prepare(ctx, q, o)
	q, lq := pr.q, pr.lq

	d := views.IndexData{
		Title:             m.plural,
		Singular:          m.singular,
		Search:            q.search,
		SearchPlaceholder: "Search " + strings.ToLower(m.plural) + "…",
		Page:              q.page,
	}
	for _, f := range rt.r.fields {
		if f.meta().searchable && !f.meta().sensitive && rt.canSee(ctx, f) {
			d.Searchable = true
		}
	}
	if rt.writer != nil && rt.p.can(ctx, rt.perm("create")) && o.parent == nil {
		d.CreateURL, d.CreateLabel = rt.basePath()+"/new", "Create "+m.singular
	}
	if o.parent == nil && rt.p.can(ctx, rt.perm("export")) {
		d.ExportURL = rt.basePath() + "/export.csv"
		if v := q.values(m.perPage); v != "" {
			d.ExportURL += "?" + v
		}
	}
	order := map[string]int{}
	for i, s := range lq.Sort {
		order[s.Key] = i + 1
	}
	for _, f := range pr.cols {
		fm := f.meta()
		c := views.Column{Key: fm.name, Label: fm.displayLabel(), Sortable: fm.sortable, Numeric: fm.kind == kindMoney || fm.kind == kindNumber}
		if i, ok := order[fm.name]; ok {
			c.Dir = "asc"
			if lq.Sort[i-1].Desc {
				c.Dir = "desc"
			}
			if len(lq.Sort) > 1 {
				c.Order = strconv.Itoa(i)
			}
		}
		d.Columns = append(d.Columns, c)
	}
	if o.parent == nil {
		for _, per := range m.perChoices {
			d.PerPage = append(d.PerPage, views.PerChoice{N: per, Selected: per == q.per})
		}
		rt.filterBar(ctx, &d, pr)
		rt.lensTabs(ctx, &d, pr)
		rt.viewsMenu(ctx, &d, pr)
		for _, f := range pr.choices {
			d.ColumnChoices = append(d.ColumnChoices, views.ColumnChoice{Key: f.meta().name, Label: f.meta().displayLabel(), On: slices.Contains(pr.cols, f)})
		}
		for _, a := range rt.actions {
			am := a.actionMeta()
			if am.mode&modeBulk != 0 && offeredIn(am, lq.Trash) && rt.p.can(ctx, am.perm(m.kind)) {
				d.BulkActions = append(d.BulkActions, views.ActionButton{Key: am.key, Label: am.label, Resource: m.slug, Destructive: am.destructive})
			}
		}
		d.Selectable = len(d.BulkActions) > 0
	}
	rowActions := rt.rowActionsAllowed(ctx)

	page, err := rt.r.repo.List(ctx, lq)
	if err != nil {
		slog.ErrorContext(ctx, "admin: list failed", "resource", m.slug, "err", err)
		d.Error = "Could not load " + strings.ToLower(m.plural) + ". Try again."
		d.PageText = strconv.Itoa(q.page)
		return indexResult{data: d, q: q, url: rt.indexURL(q)}
	}
	env := rt.env(false)
	trashed := rt.trashedOf(ctx, lq.Trash, page.Items)
	d.AllOnPage = len(page.Items) > 0
	for i := range page.Items {
		row := &page.Items[i]
		id := rt.formatID(rt.r.key(row))
		inTrash := trashed[rt.r.key(row)]
		r := views.Row{ID: id, Href: rt.rowPath(rt.r.key(row)), Selected: o.all || o.selected[id]}
		if inTrash {
			r.Href = trashedHref(r.Href)
		}
		if !r.Selected {
			d.AllOnPage = false
		}
		for _, f := range pr.cols {
			r.Cells = append(r.Cells, f.cell(ctx, env, row))
		}
		if len(rowActions) > 0 {
			for _, a := range rowActions {
				if offeredOn(a.actionMeta(), inTrash) && rt.p.require(ctx, a.actionMeta().perm(m.kind), row) == nil && a.available(ctx, row) {
					am := a.actionMeta()
					r.Actions = append(r.Actions, views.ActionButton{Key: am.key, Label: am.label, Resource: m.slug, Row: id, Destructive: am.destructive})
				}
			}
		}
		d.Rows = append(d.Rows, r)
	}
	d.RowActions = len(rowActions) > 0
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
	n := len(o.selected)
	if o.all {
		n = int(pm.Total)
		d.AllMatching = true
	}
	d.SelectedCount = n
	if n > 0 {
		d.SelectedText = groupDigits(strconv.Itoa(n)) + " selected"
	}
	d.CanSelectAll = d.Selectable && d.AllOnPage && !o.all && pm.Total > int64(len(page.Items))
	switch {
	case q.search != "":
		d.EmptyText = "No " + strings.ToLower(m.plural) + " match “" + q.search + "”."
	case len(pr.active) > 0:
		d.EmptyText = "No " + strings.ToLower(m.plural) + " match these filters."
	case q.page > 1 && pm.Total > 0:
		d.EmptyText = "This page is past the last one."
	default:
		d.EmptyText = "No " + strings.ToLower(m.plural) + " yet."
	}
	return indexResult{data: d, q: q, url: rt.indexURL(q)}
}

func (rt *resRT[T, ID]) rowActionsAllowed(ctx context.Context) []ActionDef[T, ID] {
	var out []ActionDef[T, ID]
	for _, a := range rt.actions {
		am := a.actionMeta()
		if am.mode&modeRow != 0 && rt.p.can(ctx, am.perm(rt.m.kind)) {
			out = append(out, a)
		}
	}
	return out
}

func (rt *resRT[T, ID]) filterBar(ctx context.Context, d *views.IndexData, pr prepared[T]) {
	for _, f := range rt.filters {
		fd := f.filterDef()
		fc := views.FilterControl{Key: fd.key, Label: fd.label, Input: string(fd.input), Multiple: fd.multiple}
		fv, active := pr.active[fd.key]
		if active {
			fc.Active = true
			fc.Value = fd.format(fv)
			d.ActiveFilters++
		}
		opts := fd.opts
		if fd.target != nil {
			opts = rt.targetOptions(ctx, fd, fv.Values)
		}
		var labels []string
		for _, o := range opts {
			sel := active && slices.Contains(fv.Values, o.Value)
			fc.Options = append(fc.Options, views.FormOption{Value: o.Value, Label: o.Label, Selected: sel, Disabled: o.disabled})
			if sel {
				labels = append(labels, o.Label)
			}
		}
		switch fd.input {
		case FilterInputBool:
			if active {
				fc.Summary = "No"
				if fv.Values[0] == "true" {
					fc.Summary = "Yes"
				}
			}
			fc.Options = []views.FormOption{{Value: "true", Label: "Yes", Selected: active && fv.Values[0] == "true"}, {Value: "false", Label: "No", Selected: active && fv.Values[0] == "false"}}
		case FilterInputDates, FilterInputNumber:
			if active {
				fc.From, fc.To = fv.Values[0], fv.Values[1]
				switch {
				case fc.From == "":
					fc.Summary = "≤ " + fc.To
				case fc.To == "":
					fc.Summary = "≥ " + fc.From
				default:
					fc.Summary = fc.From + " – " + fc.To
				}
			}
		case FilterInputText:
			if active {
				fc.Summary = fv.Values[0]
			}
		default:
			if active {
				fc.Summary = strings.Join(labels, ", ")
				if fc.Summary == "" {
					fc.Summary = strings.Join(fv.Values, ", ")
				}
			}
		}
		d.Filters = append(d.Filters, fc)
	}
}

// targetOptions lists up to 50 rows of a FilterBelongsTo target the subject
// may list, plus the ones already chosen.
func (rt *resRT[T, ID]) targetOptions(ctx context.Context, fd *filterDef, chosen []string) []Option {
	trt, err := fd.target(rt.p)
	if err != nil {
		return nil
	}
	items, err := trt.searchOptions(ctx, "", 50)
	if err != nil {
		return nil
	}
	var out []Option
	seen := map[string]bool{}
	for _, it := range items {
		out = append(out, Opt(it.ID, it.Title))
		seen[it.ID] = true
	}
	for _, id := range chosen {
		if !seen[id] {
			if title, _, err := trt.titleOf(ctx, id); err == nil {
				out = append(out, Opt(id, title))
			}
		}
	}
	return out
}

func (rt *resRT[T, ID]) lensTabs(ctx context.Context, d *views.IndexData, pr prepared[T]) {
	var tabs []views.LensTab
	for _, l := range rt.r.lenses {
		if l.can == "" || rt.p.can(ctx, l.can) {
			tabs = append(tabs, views.LensTab{Key: l.key, Label: l.label, Active: pr.lens != nil && pr.lens.key == l.key})
		}
	}
	if len(tabs) > 0 {
		d.Lenses = append([]views.LensTab{{Label: "All", Active: pr.lens == nil}}, tabs...)
	}
}

func (rt *resRT[T, ID]) viewsMenu(ctx context.Context, d *views.IndexData, pr prepared[T]) {
	if rt.p.state == nil {
		return
	}
	d.CanShareViews = rt.p.can(ctx, rt.perm("share-view"))
	vs, err := rt.p.state.SavedViews(ctx, rt.p.id, rt.m.slug, Actor(ctx))
	if err != nil {
		slog.ErrorContext(ctx, "admin: saved views failed", "resource", rt.m.slug, "err", err)
		return
	}
	for _, v := range vs {
		it := views.SavedViewItem{ID: v.ID, Name: v.Name, Shared: v.Shared, Mine: v.Subject == Actor(ctx), Active: pr.view != nil && pr.view.ID == v.ID}
		if it.Active {
			d.ViewName = v.Name
		}
		d.Views = append(d.Views, it)
	}
}

func (rt *resRT[T, ID]) indexURL(q indexQuery) string {
	u := rt.basePath()
	if v := q.values(rt.m.perPage); v != "" {
		u += "?" + v
	}
	return u
}
