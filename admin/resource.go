package admin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/auth/rbac"
)

type resourceMeta struct {
	slug, kind       string
	singular, plural string
	navMeta
	perPage        int
	perChoices     []int
	defaultSort    string
	defaultDesc    bool
	requireTxAudit bool
	txActions      []string
	queuedActions  []string
	idParse        func(string) (any, error)
	idFormat       func(any) string
	cards          []*Metric
	globalSearch   int
	pages          []*pageDef
	softDeletes    bool
	errs           []error
}

// Labels sets the singular and plural names, such as "Product", "Products".
func Labels(singular, plural string) ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) { m.singular, m.plural = singular, plural })
}

// Icon names the sidebar icon: package, receipt, users, shopping-cart,
// tag, folder, file-text, box, settings, inbox, layout-dashboard, or a
// symbol added with WithIcons.
func Icon(name string) NavItemOption {
	return navOpt(func(m *navMeta) { m.icon = name })
}

// Kind sets the rbac kind, the part before the colon in "product:update".
// Default: the slug without a trailing s.
func Kind(kind string) ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) { m.kind = kind })
}

// PerPage sets the default page size and the choices offered.
func PerPage(n int, choices ...int) ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) { m.perPage, m.perChoices = n, choices })
}

// DefaultSort orders the index by a Sortable field when the URL names none.
func DefaultSort(key string, desc bool) ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) { m.defaultSort, m.defaultDesc = key, desc })
}

// RequireTxAudit refuses to register the resource on a panel without
// WithTxAudit, so its writes and their audit events commit together.
func RequireTxAudit() ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) { m.requireTxAudit = true })
}

// WithSoftDeletes turns on the trash for a resource whose repository is
// SoftDeletable, such as a NockRepo with SoftDelete: the index gets a
// Trashed filter (live rows by default, With trashed, Only trashed); Delete
// moves a row to the trash; and the Restore and Force delete row and bulk
// actions, which need "<kind>:restore" and "<kind>:force_delete" and are
// audited like other actions, inside the panel's transaction when it has
// one, work on trashed rows only. Every other read, such as search,
// pickers, relation managers, and the detail and edit views, sees live
// rows only.
func WithSoftDeletes() ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) { m.softDeletes = true })
}

// IDCodec parses and formats IDs of a type other than string, int, int32,
// and int64.
func IDCodec(parse func(string) (any, error), format func(any) string) ResourceOption {
	return resourceOptionFunc(func(m *resourceMeta) { m.idParse, m.idFormat = parse, format })
}

// Registrable is something a Panel can register: a resource or a custom
// page.
type Registrable interface {
	register(p *Panel) (resourceRT, error)
}

// Resource is a typed admin resource over rows of type T keyed by ID.
type Resource[T any, ID comparable] struct {
	meta      resourceMeta
	repo      Repository[T, ID]
	key       func(*T) ID
	title     func(*T) string
	subtitle  func(*T) string
	fields    []FieldDef[T]
	actions   []ActionDef[T, ID]
	filters   []Filter
	lenses    []LensDef
	relations []*RelationDef[ID]
}

var slugRE = nameRE

// NewResource defines a resource served at /<panel>/<slug>.
func NewResource[T any, ID comparable](slug string, repo Repository[T, ID], opts ...ResourceOption) *Resource[T, ID] {
	r := &Resource[T, ID]{meta: resourceMeta{slug: slug, perPage: 25, perChoices: []int{10, 25, 50, 100}}, repo: repo}
	for _, o := range opts {
		o.applyResource(&r.meta)
	}
	if r.meta.kind == "" {
		r.meta.kind = strings.TrimSuffix(slug, "s")
	}
	if r.meta.plural == "" {
		r.meta.plural = humanize(slug)
	}
	if r.meta.singular == "" {
		r.meta.singular = humanize(r.meta.kind)
	}
	if r.meta.icon == "" {
		r.meta.icon = "box"
	}
	return r
}

// Key reads the row's ID. Required.
func (r *Resource[T, ID]) Key(fn func(*T) ID) *Resource[T, ID] { r.key = fn; return r }

// Title is the row's display name. Required.
func (r *Resource[T, ID]) Title(fn func(*T) string) *Resource[T, ID] { r.title = fn; return r }

// Subtitle is shown under the title on the detail view.
func (r *Resource[T, ID]) Subtitle(fn func(*T) string) *Resource[T, ID] { r.subtitle = fn; return r }

// Fields sets the resource's fields, in display order.
func (r *Resource[T, ID]) Fields(fs ...FieldDef[T]) *Resource[T, ID] {
	r.fields = append(r.fields, fs...)
	return r
}

// Actions adds row and bulk actions.
func (r *Resource[T, ID]) Actions(as ...ActionDef[T, ID]) *Resource[T, ID] {
	r.actions = append(r.actions, as...)
	return r
}

// Filters adds the filters of the index's filter bar.
func (r *Resource[T, ID]) Filters(fs ...Filter) *Resource[T, ID] {
	r.filters = append(r.filters, fs...)
	return r
}

// Lenses adds presets shown as tabs above the index.
func (r *Resource[T, ID]) Lenses(ls ...LensDef) *Resource[T, ID] {
	r.lenses = append(r.lenses, ls...)
	return r
}

// Relations adds relation managers to the detail view.
func (r *Resource[T, ID]) Relations(rs ...*RelationDef[ID]) *Resource[T, ID] {
	r.relations = append(r.relations, rs...)
	return r
}

func (r *Resource[T, ID]) register(p *Panel) (resourceRT, error) {
	m := r.meta
	var errs []error
	errs = append(errs, m.errs...)
	if !slugRE.MatchString(m.slug) || m.slug == "pages" {
		errs = append(errs, fmt.Errorf("slug %q must be lower snake case and not \"pages\"", m.slug))
	}
	if r.repo == nil {
		errs = append(errs, errors.New("no repository"))
	}
	if r.key == nil {
		errs = append(errs, errors.New("Key is required"))
	}
	if r.title == nil {
		errs = append(errs, errors.New("Title is required"))
	}
	if m.perPage < 1 || m.perPage > 100 {
		errs = append(errs, fmt.Errorf("PerPage %d must be between 1 and 100", m.perPage))
	}
	if !slices.Contains(m.perChoices, m.perPage) {
		m.perChoices = append(slices.Clone(m.perChoices), m.perPage)
		slices.Sort(m.perChoices)
	}
	if m.requireTxAudit && p.txRec == nil {
		errs = append(errs, errors.New("RequireTxAudit needs a panel WithTxAudit"))
	}
	rt := &resRT[T, ID]{r: r, m: m, p: p, byName: map[string]FieldDef[T]{}, deps: map[string]bool{},
		actions: slices.Clone(r.actions), filters: slices.Clone(r.filters)}
	rt.writer, _ = r.repo.(Writer[T, ID])
	_, rt.nockBacked = r.repo.(nockRepo)
	if m.softDeletes {
		sd, ok := r.repo.(SoftDeletable[T, ID])
		if nr, isNock := r.repo.(interface{ softDeletes() bool }); isNock && !nr.softDeletes() {
			ok = false
		}
		if !ok || rt.writer == nil {
			errs = append(errs, errors.New("WithSoftDeletes needs a writable SoftDeletable repository, such as a NockRepo with SoftDelete"))
		} else {
			rt.trash = sd
			rt.filters = append(rt.filters, trashFilter())
			rt.actions = append(rt.actions, rt.trashActions()...)
		}
	}
	if err := rt.initIDCodec(); err != nil {
		errs = append(errs, err)
	}
	for _, f := range r.fields {
		fm := f.meta()
		errs = append(errs, fm.errs...)
		if _, dup := rt.byName[fm.name]; dup {
			errs = append(errs, fmt.Errorf("duplicate field %q", fm.name))
		}
		rt.byName[fm.name] = f
		if fm.sensitive && fm.auditValues {
			errs = append(errs, fmt.Errorf("field %q is both Sensitive and AuditValues", fm.name))
		}
		for _, o := range fm.opts {
			if !o.tone.valid() {
				errs = append(errs, fmt.Errorf("field %q: option %q has an unknown tone", fm.name, o.Value))
			}
		}
	}
	for _, f := range r.fields {
		for _, d := range f.meta().dependsOn {
			if _, ok := rt.byName[d]; !ok {
				errs = append(errs, fmt.Errorf("field %q depends on unknown field %q", f.meta().name, d))
			}
			rt.deps[d] = true
		}
	}
	if m.defaultSort != "" {
		if f, ok := rt.byName[m.defaultSort]; !ok || !f.meta().sortable {
			errs = append(errs, fmt.Errorf("DefaultSort %q is not a Sortable field", m.defaultSort))
		}
	}
	keys := map[string]bool{}
	for _, a := range rt.actions {
		am := a.actionMeta()
		errs = append(errs, am.errs...)
		if keys[am.key] || slices.Contains([]string{"list", "view", "create", "update", "delete", "export", "share-view"}, am.key) {
			errs = append(errs, fmt.Errorf("action key %q is taken", am.key))
		}
		keys[am.key] = true
		if am.transactional {
			rt.m.txActions = append(rt.m.txActions, am.key)
		}
		if am.queued {
			rt.m.queuedActions = append(rt.m.queuedActions, am.key)
		}
	}
	fkeys := map[string]bool{}
	for _, f := range rt.filters {
		if f == nil {
			errs = append(errs, errors.New("nil filter"))
			continue
		}
		fd := f.filterDef()
		errs = append(errs, fd.errs...)
		if fkeys[fd.key] {
			errs = append(errs, fmt.Errorf("duplicate filter %q", fd.key))
		}
		fkeys[fd.key] = true
		if fd.expr == nil && rt.nockBacked {
			errs = append(errs, fmt.Errorf("filter %q is key-only; a NockRepo needs a column-bound filter", fd.key))
		}
	}
	lkeys := map[string]bool{}
	for _, l := range r.lenses {
		errs = append(errs, l.errs...)
		if lkeys[l.key] {
			errs = append(errs, fmt.Errorf("duplicate lens %q", l.key))
		}
		lkeys[l.key] = true
		if len(l.where) > 0 && !rt.nockBacked {
			errs = append(errs, fmt.Errorf("lens %q: Where needs a NockRepo; use FilterPreset with a custom repository", l.key))
		}
		for k := range l.presets {
			if !fkeys[k] {
				errs = append(errs, fmt.Errorf("lens %q presets unknown filter %q", l.key, k))
			}
		}
		if l.sort != "" {
			if f, ok := rt.byName[strings.TrimPrefix(l.sort, "-")]; !ok || !f.meta().sortable {
				errs = append(errs, fmt.Errorf("lens %q sorts by %q, which is not a Sortable field", l.key, l.sort))
			}
		}
		for _, c := range l.cols {
			if _, ok := rt.byName[c]; !ok {
				errs = append(errs, fmt.Errorf("lens %q shows unknown field %q", l.key, c))
			}
		}
	}
	rkeys := map[string]bool{}
	for _, rel := range r.relations {
		if rel == nil {
			errs = append(errs, errors.New("nil relation"))
			continue
		}
		errs = append(errs, rel.errs...)
		if rkeys[rel.name] {
			errs = append(errs, fmt.Errorf("duplicate relation %q", rel.name))
		}
		rkeys[rel.name] = true
	}
	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("resource %q: %w", m.slug, err)
	}
	return rt, nil
}

// resourceRT is a registered resource with its types erased, so the panel
// and the views handle every resource alike.
type resourceRT interface {
	info() *resourceMeta
	writable() bool
	permissions() []rbac.Permission
	// check reports what only the whole panel can tell: missing services
	// and targets that are not registered.
	check(p *Panel) []error
	index(ctx context.Context, q indexQuery, o indexOpts) indexResult
	detail(ctx context.Context, rawID string, trashed bool) (detailResult, error)
	openForm(ctx context.Context, rawID string, parent *formParent) (formHandle, error)
	deleteRow(ctx context.Context, rawID string) error
	runAction(ctx context.Context, rawID, key string) (Result, error)
	openAction(ctx context.Context, key string, t actionTarget) (*actionState, error)
	export(ctx context.Context, q indexQuery, w io.Writer) (int, error)
	columns(ctx context.Context, cols []string) []string
	searchOptions(ctx context.Context, term string, limit int) ([]OptionItem, error)
	titleOf(ctx context.Context, rawID string) (title, href string, err error)
	relation(name string) relationRT
	relationTabs(ctx context.Context) []relationRT
	findAny(ctx context.Context, rawID string) (any, error)
	authorizeRow(ctx context.Context, rawID string, perm rbac.Permission) error
	inParent(ctx context.Context, sc parentScope, rawID string) error
	fileOf(ctx context.Context, rawID, field string) (string, error)
	fieldMeta(name string) *fieldMeta
	fieldForColumn(col string) string
	actionLabel(key string) string
	canUpdate(ctx context.Context, rawID string) bool
	paletteSearchable(ctx context.Context) bool
	paletteSearch(ctx context.Context, term string) ([]views.PaletteItem, error)
	recordPage(slug string) *pageDef
	inspect() resourceInspect
}

func (rt *resRT[T, ID]) canUpdate(ctx context.Context, rawID string) bool {
	if rt.p.require(ctx, rt.perm("update"), nil) != nil {
		return false
	}
	_, row, err := rt.find(ctx, rawID)
	return err == nil && rt.p.require(ctx, rt.perm("update"), row) == nil
}

type nockRepo interface {
	// findVersioned reads the row and its optimistic-lock version in one
	// statement, so both come from the same snapshot. version is nil
	// without Version.
	findVersioned(ctx context.Context, id any) (row any, version any, err error)
}

type resRT[T any, ID comparable] struct {
	r          *Resource[T, ID]
	m          resourceMeta
	p          *Panel
	writer     Writer[T, ID]
	trash      SoftDeletable[T, ID]
	actions    []ActionDef[T, ID]
	filters    []Filter
	nockBacked bool
	parseID    func(string) (ID, error)
	formatID   func(ID) string
	byName     map[string]FieldDef[T]
	deps       map[string]bool
}

func (rt *resRT[T, ID]) info() *resourceMeta { return &rt.m }
func (rt *resRT[T, ID]) writable() bool      { return rt.writer != nil }

func (rt *resRT[T, ID]) perm(verb string) rbac.Permission {
	return rbac.Permission(rt.m.kind + ":" + verb)
}

func (rt *resRT[T, ID]) permissions() []rbac.Permission {
	perms := []rbac.Permission{rt.perm("list"), rt.perm("view"), rt.perm("export"), rt.perm("share-view")}
	if rt.writer != nil {
		perms = append(perms, rt.perm("create"), rt.perm("update"), rt.perm("delete"))
	}
	for _, l := range rt.r.lenses {
		if l.can != "" {
			perms = append(perms, l.can)
		}
	}
	for _, rel := range rt.r.relations {
		if rel.can != "" {
			perms = append(perms, rel.can)
		}
	}
	for _, f := range rt.r.fields {
		if c := f.meta().can; c != "" {
			perms = append(perms, c)
		}
		if c := f.meta().canEdit; c != "" {
			perms = append(perms, c)
		}
	}
	for _, a := range rt.actions {
		perms = append(perms, a.actionMeta().perm(rt.m.kind))
	}
	for _, d := range rt.m.pages {
		if d.meta.can != "" {
			perms = append(perms, d.meta.can)
		}
	}
	for _, m := range rt.m.cards {
		if m.can != "" {
			perms = append(perms, m.can)
		}
	}
	return perms
}

func (rt *resRT[T, ID]) initIDCodec() error {
	c, err := codecFor[ID](&rt.m)
	rt.parseID, rt.formatID = c.parse, c.format
	return err
}

type idCodec[ID comparable] struct {
	parse  func(string) (ID, error)
	format func(ID) string
}

// codecFor is the ID codec of a resource: its IDCodec, or the default for
// string and integer IDs.
func codecFor[ID comparable](m *resourceMeta) (idCodec[ID], error) {
	if m.idParse != nil && m.idFormat != nil {
		parse, format := m.idParse, m.idFormat
		return idCodec[ID]{
			parse: func(s string) (ID, error) {
				v, err := parse(s)
				if err != nil {
					var zero ID
					return zero, err
				}
				id, ok := v.(ID)
				if !ok {
					return id, fmt.Errorf("IDCodec parsed %T, not the resource's ID type", v)
				}
				return id, nil
			},
			format: func(id ID) string { return format(id) },
		}, nil
	}
	c := defaultIDCodec[ID]()
	var zero ID
	switch any(zero).(type) {
	case string, int, int32, int64:
		return c, nil
	}
	return c, fmt.Errorf("ID type %T needs IDCodec", zero)
}

func defaultIDCodec[ID comparable]() idCodec[ID] {
	return idCodec[ID]{
		parse: func(s string) (ID, error) {
			var id ID
			var err error
			switch p := any(&id).(type) {
			case *string:
				*p = s
			case *int:
				*p, err = strconv.Atoi(s)
			case *int32:
				var n int64
				n, err = strconv.ParseInt(s, 10, 32)
				*p = int32(n)
			case *int64:
				*p, err = strconv.ParseInt(s, 10, 64)
			default:
				err = ErrNotFound
			}
			if err != nil || s == "" {
				return id, ErrNotFound
			}
			return id, nil
		},
		format: func(id ID) string {
			switch x := any(id).(type) {
			case string:
				return x
			case int:
				return strconv.Itoa(x)
			case int32:
				return strconv.FormatInt(int64(x), 10)
			case int64:
				return strconv.FormatInt(x, 10)
			}
			return fmt.Sprint(id)
		},
	}
}

// targetOf finds the runtime of target among the panel's resources, for
// BelongsTo fields, filters, and relations.
func targetOf[R any, RID comparable](target *Resource[R, RID]) func(p *Panel) (resourceRT, error) {
	return func(p *Panel) (resourceRT, error) {
		if target == nil {
			return nil, errors.New("nil target resource")
		}
		rt, ok := p.bySlug[target.meta.slug]
		if typed, same := rt.(*resRT[R, RID]); !ok || !same || typed.r != target {
			return nil, fmt.Errorf("target resource %q is not registered on panel %q", target.meta.slug, p.id)
		}
		return rt, nil
	}
}

func (rt *resRT[T, ID]) basePath() string { return rt.p.prefix + "/" + rt.m.slug }

func (rt *resRT[T, ID]) rowPath(id ID) string {
	return rt.basePath() + "/" + url.PathEscape(rt.formatID(id))
}

// find loads a row through the repository, which applies its scope.
func (rt *resRT[T, ID]) find(ctx context.Context, rawID string) (ID, *T, error) {
	id, err := rt.parseID(rawID)
	if err != nil {
		return id, nil, ErrNotFound
	}
	row, err := rt.r.repo.Find(ctx, id)
	if err != nil {
		if isNotFound(err) {
			return id, nil, ErrNotFound
		}
		return id, nil, err
	}
	return id, &row, nil
}

// findVersioned is find plus the row's optimistic-lock version, read
// together.
func (rt *resRT[T, ID]) findVersioned(ctx context.Context, rawID string) (ID, *T, any, error) {
	vr, ok := rt.r.repo.(nockRepo)
	if !ok {
		id, row, err := rt.find(ctx, rawID)
		return id, row, nil, err
	}
	id, err := rt.parseID(rawID)
	if err != nil {
		return id, nil, nil, ErrNotFound
	}
	got, version, err := vr.findVersioned(ctx, id)
	if err != nil {
		if isNotFound(err) {
			return id, nil, nil, ErrNotFound
		}
		return id, nil, nil, err
	}
	row := got.(T)
	return id, &row, version, nil
}

func (rt *resRT[T, ID]) canSee(ctx context.Context, f FieldDef[T]) bool {
	c := f.meta().can
	return c == "" || rt.p.can(ctx, c)
}

func (rt *resRT[T, ID]) env(detail bool) *renderEnv {
	return &renderEnv{
		tz: rt.p.tz, moneyFn: rt.p.money, markdown: rt.p.markdown, detail: detail,
		fileURL: func(row any, field string) string {
			r, ok := row.(*T)
			if !ok {
				return ""
			}
			return rt.rowPath(rt.r.key(r)) + "/files/" + field
		},
		thumbs: rt.p.images != nil,
	}
}

func (rt *resRT[T, ID]) check(p *Panel) []error {
	var errs []error
	for _, k := range rt.m.queuedActions {
		if p.queue == nil {
			errs = append(errs, fmt.Errorf("action %q is queued but the panel has no WithQueue", k))
		}
	}
	for _, f := range rt.r.fields {
		fm := f.meta()
		if fm.target != nil {
			if _, err := fm.target(p); err != nil {
				errs = append(errs, fmt.Errorf("field %q: %w", fm.name, err))
			}
		}
		if fm.upload != nil && p.store == nil {
			errs = append(errs, fmt.Errorf("field %q uploads files but the panel has no WithStorage", fm.name))
		}
	}
	for _, f := range rt.filters {
		if fd := f.filterDef(); fd.target != nil {
			if _, err := fd.target(p); err != nil {
				errs = append(errs, fmt.Errorf("filter %q: %w", fd.key, err))
			}
		}
	}
	for _, rel := range rt.r.relations {
		trt, err := rel.target(p)
		if err != nil {
			errs = append(errs, fmt.Errorf("relation %q: %w", rel.name, err))
			continue
		}
		if rel.kind == relHasMany && trt.fieldForColumn(rel.fk) == "" {
			errs = append(errs, fmt.Errorf("relation %q: child %q has no field bound to column %q", rel.name, trt.info().slug, rel.fk))
		}
		if rel.kind == relBelongsToMany && !p.hasTx() {
			errs = append(errs, fmt.Errorf("relation %q needs WithDB or WithTx", rel.name))
		}
	}
	for i := range errs {
		errs[i] = fmt.Errorf("resource %q: %w", rt.m.slug, errs[i])
	}
	return errs
}
