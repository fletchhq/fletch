package admin

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
)

// BelongsTo is a reference to a row of target. Forms pick it with a search
// box that runs as the current subject, so target's list permission and
// scope apply; without list on target the field is read-only. A saved value
// must be a row the subject can see.
func BelongsTo[T any, R any, RID comparable](name string, get Getter[T, RID], target *Resource[R, RID]) *Field[T, RID] {
	ids := defaultIDCodec[RID]()
	if target != nil {
		if c, err := codecFor[RID](&target.meta); err == nil {
			ids = c
		}
	}
	c := codec[RID]{
		parse: func(_ *renderEnv, raw []string) (RID, bool, error) {
			s := strings.TrimSpace(first(raw))
			if s == "" {
				var zero RID
				return zero, true, nil
			}
			v, err := ids.parse(s)
			if err != nil {
				return v, false, errors.New("is not a valid choice")
			}
			return v, false, nil
		},
		form:  func(_ *renderEnv, v RID) []string { return []string{ids.format(v)} },
		show:  func(_ *renderEnv, v RID) string { return ids.format(v) },
		equal: func(a, b RID) bool { return a == b },
	}
	f := newField(kindBelongsTo, name, get, c)
	f.target = targetOf(target)
	if target == nil {
		f.errs = append(f.errs, fmt.Errorf("field %q: BelongsTo needs a target resource", name))
	}
	return f
}

// comboItems searches trt as the subject in ctx.
func comboItems(ctx context.Context, trt resourceRT, term string) ([]views.ComboItem, error) {
	items, err := trt.searchOptions(ctx, term, 20)
	if err != nil {
		return nil, err
	}
	out := make([]views.ComboItem, len(items))
	for i, it := range items {
		out[i] = views.ComboItem{ID: it.ID, Title: it.Title, Subtitle: it.Subtitle}
	}
	return out, nil
}

// searchOptions lists rows matching term for pickers, as the subject in
// ctx: it needs the list permission and goes through the repository's
// scope.
func (rt *resRT[T, ID]) searchOptions(ctx context.Context, term string, limit int) ([]OptionItem, error) {
	if err := rt.p.require(ctx, rt.perm("list"), nil); err != nil {
		return nil, err
	}
	term = strings.TrimSpace(term)
	if len([]rune(term)) > 200 {
		term = string([]rune(term)[:200])
	}
	if o, ok := rt.r.repo.(Optioner); ok {
		return o.Options(ctx, term, limit)
	}
	pr := rt.prepare(ctx, indexQuery{search: term}, indexOpts{parent: &parentScope{perPage: limit}})
	page, err := rt.r.repo.List(ctx, pr.lq)
	if err != nil {
		return nil, err
	}
	out := make([]OptionItem, 0, len(page.Items))
	for i := range page.Items {
		row := &page.Items[i]
		it := OptionItem{ID: rt.formatID(rt.r.key(row)), Title: rt.r.title(row)}
		if rt.r.subtitle != nil {
			it.Subtitle = rt.r.subtitle(row)
		}
		out = append(out, it)
	}
	return out, nil
}

// titleOf finds a row through the repository's scope and returns its title,
// and its detail link when the subject may view it.
func (rt *resRT[T, ID]) titleOf(ctx context.Context, rawID string) (string, string, error) {
	id, row, err := rt.find(ctx, rawID)
	if err != nil {
		return "", "", err
	}
	href := ""
	if rt.p.require(ctx, rt.perm("view"), row) == nil {
		href = rt.rowPath(id)
	}
	return rt.r.title(row), href, nil
}

// authorizeRow finds a row through the repository's scope and checks perm
// on it as the subject in ctx.
func (rt *resRT[T, ID]) authorizeRow(ctx context.Context, rawID string, perm rbac.Permission) error {
	if err := rt.p.require(ctx, perm, nil); err != nil {
		return err
	}
	_, row, err := rt.find(ctx, rawID)
	if err != nil {
		return err
	}
	return rt.p.require(ctx, perm, row)
}

// maxMemberScan bounds the pages inParent reads from a repository that
// cannot filter by key.
const maxMemberScan = 100

// inParent reports, as ErrNotFound, whether rawID is not a row of sc: a
// row the subject can see that the relation lists for its parent.
func (rt *resRT[T, ID]) inParent(ctx context.Context, sc parentScope, rawID string) error {
	id, _, err := rt.find(ctx, rawID)
	if err != nil {
		return err
	}
	lq := ListQuery{Where: slices.Clone(sc.where), Parent: sc.ref, Page: 1, PerPage: 100}
	if nr, ok := rt.r.repo.(*NockRepository[T, ID]); ok {
		lq.Where, lq.PerPage = append(lq.Where, nr.pk.Eq(id)), 1
	}
	for range maxMemberScan {
		page, err := rt.r.repo.List(ctx, lq)
		if err != nil {
			return err
		}
		for i := range page.Items {
			if rt.r.key(&page.Items[i]) == id {
				return nil
			}
		}
		if !page.HasNext || len(page.Items) == 0 {
			break
		}
		lq.Page++
	}
	return ErrNotFound
}

func (rt *resRT[T, ID]) findAny(ctx context.Context, rawID string) (any, error) {
	_, row, err := rt.find(ctx, rawID)
	return row, err
}

// RelationDef is a relation manager on the detail view of a resource keyed
// by ID. Build one with HasMany, HasManyVia, or BelongsToMany.
type RelationDef[ID comparable] struct {
	name, label string
	kind        string
	can         rbac.Permission
	perPage     int
	inline      bool
	cols        []string
	fk          string
	target      func(p *Panel) (resourceRT, error)
	scope       func(parent ID) parentScope
	attach      func(ctx context.Context, parent ID, related string) error
	detach      func(ctx context.Context, parent ID, related string) error
	errs        []error
}

const (
	relHasMany       = "has_many"
	relHasManyVia    = "has_many_via"
	relBelongsToMany = "belongs_to_many"
)

func newRelation[ID comparable](kind, name string) *RelationDef[ID] {
	r := &RelationDef[ID]{name: name, kind: kind, perPage: 10}
	if !validName(name) {
		r.errs = append(r.errs, fmt.Errorf("relation name %q must be lower snake case", name))
	}
	return r
}

// HasMany lists the rows of child whose fk column holds the parent's ID.
// child needs a NockRepo; use HasManyVia for other repositories. Create
// opens child's form with fk set to the parent and locked.
func HasMany[ID comparable, C any, CID comparable](name string, child *Resource[C, CID], fk nock.Col[ID]) *RelationDef[ID] {
	r := newRelation[ID](relHasMany, name)
	r.target, r.fk = targetOf(child), fk.ColumnName()
	if child != nil {
		if _, ok := child.repo.(nockRepo); !ok {
			r.errs = append(r.errs, fmt.Errorf("relation %q: HasMany needs a NockRepo child; use HasManyVia", name))
		}
	}
	r.scope = func(parent ID) parentScope { return parentScope{where: []nock.Expr{fk.Eq(parent)}} }
	return r
}

// HasManyVia lists rows of child through child's own repository, which
// reads the parent from ListQuery.Parent.
func HasManyVia[ID comparable, C any, CID comparable](name string, child *Resource[C, CID]) *RelationDef[ID] {
	r := newRelation[ID](relHasManyVia, name)
	r.target = targetOf(child)
	r.scope = func(parent ID) parentScope {
		return parentScope{ref: &ParentRef{Relation: name, ID: parent}}
	}
	return r
}

// Pivot is the join table of a BelongsToMany relation.
type Pivot[ID, RID comparable] struct {
	Table   nock.TableRef
	Parent  nock.Col[ID]
	Related nock.Col[RID]
}

// BelongsToMany lists the rows of target joined to the parent through
// pivot. Attach and Detach insert and delete pivot rows in the panel's
// transaction, audited as admin.<kind>.attach and .detach, and need update
// on the parent. target needs a NockRepo.
func BelongsToMany[ID comparable, R any, RID comparable](name string, target *Resource[R, RID], pivot Pivot[ID, RID]) *RelationDef[ID] {
	r := newRelation[ID](relBelongsToMany, name)
	r.target = targetOf(target)
	var pk nock.Col[RID]
	if target != nil {
		nr, ok := target.repo.(*NockRepository[R, RID])
		if !ok {
			r.errs = append(r.errs, fmt.Errorf("relation %q: BelongsToMany needs a NockRepo target", name))
		} else {
			pk = nr.pk
		}
	}
	if pivot.Table == nil {
		r.errs = append(r.errs, fmt.Errorf("relation %q: Pivot needs a Table", name))
	}
	codec := defaultIDCodec[RID]()
	if target != nil {
		if c, err := codecFor[RID](&target.meta); err == nil {
			codec = c
		}
	}
	r.scope = func(parent ID) parentScope {
		return parentScope{where: []nock.Expr{pk.InQuery(nock.Select(pivot.Related).From(pivot.Table).Where(pivot.Parent.Eq(parent)))}}
	}
	r.attach = func(ctx context.Context, parent ID, related string) error {
		rid, err := codec.parse(related)
		if err != nil {
			return ErrNotFound
		}
		ex := Exec(ctx)
		if ex == nil {
			return errNoExecutor
		}
		n, err := nock.Count(ctx, ex, nock.Select().From(pivot.Table).Where(pivot.Parent.Eq(parent), pivot.Related.Eq(rid)))
		if err != nil || n > 0 {
			return err
		}
		_, err = nock.Exec(ctx, ex, nock.Insert(pivot.Table).Values(pivot.Parent.Set(parent), pivot.Related.Set(rid)))
		return err
	}
	r.detach = func(ctx context.Context, parent ID, related string) error {
		rid, err := codec.parse(related)
		if err != nil {
			return ErrNotFound
		}
		ex := Exec(ctx)
		if ex == nil {
			return errNoExecutor
		}
		res, err := nock.Exec(ctx, ex, nock.Delete(pivot.Table).Where(pivot.Parent.Eq(parent), pivot.Related.Eq(rid)))
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err == nil && n == 0 {
			return ErrNotFound
		}
		return nil
	}
	return r
}

// Label sets the tab label. Default: the name.
func (r *RelationDef[ID]) Label(s string) *RelationDef[ID] { r.label = s; return r }

// Can shows the relation only to subjects with perm.
func (r *RelationDef[ID]) Can(perm rbac.Permission) *RelationDef[ID] { r.can = perm; return r }

// Inline shows the manager on the parent's edit view too.
func (r *RelationDef[ID]) Inline() *RelationDef[ID] { r.inline = true; return r }

// PerPage sets the manager's page size. Default 10.
func (r *RelationDef[ID]) PerPage(n int) *RelationDef[ID] {
	if n < 1 || n > 100 {
		r.errs = append(r.errs, fmt.Errorf("relation %q: PerPage %d must be between 1 and 100", r.name, n))
	}
	r.perPage = n
	return r
}

// Columns picks the child fields the manager shows. Default: the child's
// index columns.
func (r *RelationDef[ID]) Columns(names ...string) *RelationDef[ID] {
	r.cols = append(r.cols, names...)
	return r
}

func (r *RelationDef[ID]) displayLabel() string {
	if r.label != "" {
		return r.label
	}
	return humanize(r.name)
}

// relationRT is a relation manager of one parent resource with its types
// erased.
type relationRT interface {
	key() string
	label() string
	target() (resourceRT, error)
	canAttach() bool
	// inline reports whether the manager shows on the edit view too.
	inline() bool
	// children reports whether the related rows belong to the parent, so
	// the manager may edit and delete them.
	children() bool
	list(ctx context.Context, parent string, q indexQuery) (views.IndexData, indexQuery, error)
	createURL(ctx context.Context, parent string) string
	attach(ctx context.Context, parent, related string) error
	detach(ctx context.Context, parent, related string) error
	// member checks that related is a row the relation lists for parent,
	// as the subject in ctx.
	member(ctx context.Context, parent, related string) error
}

type relHandle[T any, ID comparable] struct {
	rt  *resRT[T, ID]
	def *RelationDef[ID]
}

func (rt *resRT[T, ID]) relation(name string) relationRT {
	for _, r := range rt.r.relations {
		if r.name == name {
			return relHandle[T, ID]{rt, r}
		}
	}
	return nil
}

// relationTabs lists the relations the subject may open on row: the
// relation's Can, the child's list permission, and view on the parent.
func (rt *resRT[T, ID]) relationTabs(ctx context.Context) []relationRT {
	var out []relationRT
	for _, r := range rt.r.relations {
		if r.can != "" && !rt.p.can(ctx, r.can) {
			continue
		}
		trt, err := r.target(rt.p)
		if err != nil || !rt.p.can(ctx, rbac.Permission(trt.info().kind+":list")) {
			continue
		}
		out = append(out, relHandle[T, ID]{rt, r})
	}
	return out
}

func (h relHandle[T, ID]) key() string                 { return h.def.name }
func (h relHandle[T, ID]) label() string               { return h.def.displayLabel() }
func (h relHandle[T, ID]) target() (resourceRT, error) { return h.def.target(h.rt.p) }
func (h relHandle[T, ID]) canAttach() bool             { return h.def.attach != nil }
func (h relHandle[T, ID]) inline() bool                { return h.def.inline }
func (h relHandle[T, ID]) children() bool              { return h.def.kind != relBelongsToMany }

// parent loads the parent row as the subject and checks perm on it.
func (h relHandle[T, ID]) parent(ctx context.Context, raw string, perm rbac.Permission) (ID, *T, error) {
	id, row, err := h.rt.find(ctx, raw)
	if err != nil {
		return id, nil, err
	}
	if err := h.rt.p.require(ctx, perm, row); err != nil {
		return id, nil, err
	}
	if h.def.can != "" && !h.rt.p.can(ctx, h.def.can) {
		return id, nil, rbac.ErrForbidden
	}
	return id, row, nil
}

func (h relHandle[T, ID]) list(ctx context.Context, parent string, q indexQuery) (views.IndexData, indexQuery, error) {
	id, _, err := h.parent(ctx, parent, h.rt.perm("view"))
	if err != nil {
		return views.IndexData{}, q, err
	}
	trt, err := h.target()
	if err != nil {
		return views.IndexData{}, q, err
	}
	if err := h.rt.p.require(ctx, rbac.Permission(trt.info().kind+":list"), nil); err != nil {
		return views.IndexData{}, q, err
	}
	sc := h.def.scope(id)
	sc.cols, sc.perPage = h.def.cols, h.def.perPage
	if h.def.kind == relHasMany {
		sc.hide = trt.fieldForColumn(h.def.fk)
	}
	res := trt.index(ctx, q, indexOpts{parent: &sc})
	return res.data, res.q, nil
}

func (h relHandle[T, ID]) member(ctx context.Context, parent, related string) error {
	id, _, err := h.parent(ctx, parent, h.rt.perm("view"))
	if err != nil {
		return err
	}
	trt, err := h.target()
	if err != nil {
		return err
	}
	if err := h.rt.p.require(ctx, rbac.Permission(trt.info().kind+":list"), nil); err != nil {
		return err
	}
	return trt.inParent(ctx, h.def.scope(id), related)
}

func (h relHandle[T, ID]) createURL(ctx context.Context, parent string) string {
	if h.def.kind != relHasMany {
		return ""
	}
	trt, err := h.target()
	if err != nil || !trt.writable() || !h.rt.p.can(ctx, rbac.Permission(trt.info().kind+":create")) {
		return ""
	}
	return h.rt.p.prefix + "/" + trt.info().slug + "/new?parent=" + urlQueryEscape(h.rt.m.slug+"."+h.def.name+"."+parent)
}

func (h relHandle[T, ID]) mutatePivot(ctx context.Context, verb, parent, related string, fn func(ctx context.Context, parent ID, related string) error) error {
	p, kind := h.rt.p, h.rt.m.kind
	ev := audit.Event{Action: "admin." + kind + "." + verb, Resource: kind + "/" + parent, Metadata: map[string]any{"panel": p.id, "relation": h.def.name, "related": related}}
	if fn == nil {
		return ErrNotFound
	}
	id, _, err := h.parent(ctx, parent, h.rt.perm("update"))
	if err != nil {
		if errors.Is(err, rbac.ErrForbidden) {
			p.recordDenied(ctx, ev)
		}
		return err
	}
	trt, err := h.target()
	if err != nil {
		return err
	}
	// The related row must be one the subject may view through its scope,
	// to link it and to unlink it alike.
	if err := trt.authorizeRow(ctx, related, rbac.Permission(trt.info().kind+":view")); err != nil {
		if errors.Is(err, rbac.ErrForbidden) || isNotFound(err) {
			p.recordDenied(ctx, ev)
			return ErrNotFound
		}
		return err
	}
	ev.Resource = kind + "/" + h.rt.formatID(id)
	ev.Outcome = audit.Success
	return p.mutate(ctx, &ev, func(ctx context.Context) error { return fn(ctx, id, related) })
}

func (h relHandle[T, ID]) attach(ctx context.Context, parent, related string) error {
	return h.mutatePivot(ctx, "attach", parent, related, h.def.attach)
}

func (h relHandle[T, ID]) detach(ctx context.Context, parent, related string) error {
	return h.mutatePivot(ctx, "detach", parent, related, h.def.detach)
}

// formParent is the parent a HasMany "Create" opened a child form for: the
// child's foreign key field is set to the parent and locked, and saving
// returns to the parent.
type formParent struct {
	field string
	value string
	back  string
}

// parseFormParent reads ?parent=<slug>.<relation>.<id> for a create form of
// child, checking the relation and the parent as the subject.
func (p *Panel) parseFormParent(ctx context.Context, child resourceRT, raw string) (*formParent, error) {
	slug, rest, ok := strings.Cut(raw, ".")
	name, id, ok2 := strings.Cut(rest, ".")
	if !ok || !ok2 {
		return nil, ErrNotFound
	}
	prt, ok := p.bySlug[slug]
	if !ok {
		return nil, ErrNotFound
	}
	rel := prt.relation(name)
	if rel == nil {
		return nil, ErrNotFound
	}
	trt, err := rel.target()
	if err != nil || trt != child {
		return nil, ErrNotFound
	}
	row, err := prt.findAny(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := p.require(ctx, rbac.Permission(prt.info().kind+":view"), row); err != nil {
		return nil, err
	}
	h, ok := rel.(interface{ fkName() string })
	if !ok || h.fkName() == "" {
		return nil, ErrNotFound
	}
	return &formParent{field: h.fkName(), value: id, back: p.prefix + "/" + slug + "/" + url.PathEscape(id) + "?tab=" + name}, nil
}

func (h relHandle[T, ID]) fkName() string {
	if h.def.kind != relHasMany {
		return ""
	}
	trt, err := h.target()
	if err != nil {
		return ""
	}
	return trt.fieldForColumn(h.def.fk)
}

func relCount(d views.IndexData) string {
	if d.Error != "" {
		return ""
	}
	if d.Total == "" {
		return strconv.Itoa(len(d.Rows))
	}
	return d.Total
}
