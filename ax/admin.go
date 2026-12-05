package ax

import (
	"slices"
	"strings"
)

// AdminPanelInspect is one admin panel as the running app registered it:
// `fletch ax inspect admin` and InspectReport.Admin.
type AdminPanelInspect struct {
	ID        string                 `json:"id"`
	Path      string                 `json:"path"`
	Access    string                 `json:"access"`
	Brand     string                 `json:"brand"`
	TxAudit   bool                   `json:"tx_audit"`
	Resources []AdminResourceInspect `json:"resources"`
	Pages     []AdminPageInspect     `json:"pages"`
	Widgets   []AdminWidgetInspect   `json:"widgets"`
	// Plugins are the names of the plugins installed on the panel.
	Plugins     []string `json:"plugins,omitempty"`
	Permissions []string `json:"permissions"`
	Routes      []string `json:"routes"`
	// Diagnostics are the problems the panel finds in its own definition,
	// in the W07xx range. They carry no file position.
	Diagnostics []Diagnostic `json:"diagnostics"`
}

// AdminLabels are a resource's singular and plural names.
type AdminLabels struct {
	Singular string `json:"singular"`
	Plural   string `json:"plural"`
}

// AdminResourceInspect is one resource of a panel. Repo is
// "nock:<table>" for a NockRepo, else "custom:<Go type>".
type AdminResourceInspect struct {
	Slug     string      `json:"slug"`
	Kind     string      `json:"kind"`
	Labels   AdminLabels `json:"labels"`
	Repo     string      `json:"repo"`
	IDType   string      `json:"id_type"`
	ReadOnly bool        `json:"read_only"`
	// Scoped reports a NockRepo with Scope; Unscoped one marked Unscoped.
	Scoped         bool                   `json:"scoped"`
	Unscoped       bool                   `json:"unscoped"`
	RequireTxAudit bool                   `json:"require_tx_audit"`
	Hidden         bool                   `json:"hidden,omitempty"`
	Group          string                 `json:"group,omitempty"`
	Fields         []AdminFieldInspect    `json:"fields"`
	Filters        []AdminFilterInspect   `json:"filters"`
	Lenses         []AdminLensInspect     `json:"lenses"`
	Relations      []AdminRelationInspect `json:"relations"`
	Actions        []AdminActionInspect   `json:"actions"`
	Pages          []AdminPageInspect     `json:"pages"`
}

// AdminFieldInspect is one field. Column is "<table>.<column>" when the
// field is bound with Col. Visibility lists where it shows: index, detail,
// forms, or create.
type AdminFieldInspect struct {
	Name       string   `json:"name"`
	Kind       string   `json:"kind"`
	Column     string   `json:"column,omitempty"`
	ValueType  string   `json:"value_type"`
	Nullable   bool     `json:"nullable"`
	Required   bool     `json:"required"`
	Sortable   bool     `json:"sortable"`
	Searchable bool     `json:"searchable"`
	Visibility []string `json:"visibility"`
	Can        string   `json:"can,omitempty"`
	CanEdit    string   `json:"can_edit,omitempty"`
	Sensitive  bool     `json:"sensitive"`
	DependsOn  []string `json:"depends_on"`
	Options    []string `json:"options"`
	// Target is the slug of a BelongsTo or BelongsToMany field's resource.
	Target string `json:"target,omitempty"`
}

// AdminFilterInspect is one index filter.
type AdminFilterInspect struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Input    string `json:"input"`
	Multiple bool   `json:"multiple,omitempty"`
}

// AdminLensInspect is one saved lens of an index.
type AdminLensInspect struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Can   string `json:"can,omitempty"`
}

// AdminRelationInspect is one relation tab of a detail view.
type AdminRelationInspect struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Can    string `json:"can,omitempty"`
}

// AdminActionInspect is one action. Scope is row, bulk, or both; Mode is
// sync or queued, and JobKind the declared kind of a queued action's job.
type AdminActionInspect struct {
	Key           string   `json:"key"`
	Label         string   `json:"label"`
	Scope         string   `json:"scope"`
	Mode          string   `json:"mode"`
	JobKind       string   `json:"job_kind,omitempty"`
	Permission    string   `json:"permission"`
	Inputs        []string `json:"inputs"`
	Transactional bool     `json:"transactional"`
	Destructive   bool     `json:"destructive,omitempty"`
}

// AdminPageInspect is a custom page, or a record page of a resource.
type AdminPageInspect struct {
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	Path     string `json:"path"`
	Record   bool   `json:"record"`
	Resource string `json:"resource,omitempty"`
	Can      string `json:"can,omitempty"`
}

// AdminWidgetInspect is a dashboard widget or a resource card.
type AdminWidgetInspect struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Width    int    `json:"width"`
	Can      string `json:"can,omitempty"`
	Resource string `json:"resource,omitempty"`
}

// SetAdmin records the admin panels, ordered by path. Nil lists become
// empty ones, so the JSON never holds null.
func (r *Registry) SetAdmin(panels []AdminPanelInspect) {
	out := make([]AdminPanelInspect, len(panels))
	for i, p := range panels {
		out[i] = cloneAdminPanel(p)
	}
	slices.SortStableFunc(out, func(a, b AdminPanelInspect) int { return strings.Compare(a.Path, b.Path) })
	r.mu.Lock()
	defer r.mu.Unlock()
	r.admin = out
}

// Admin returns the recorded admin panels, or nil when none were set.
func (r *Registry) Admin() []AdminPanelInspect {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.admin == nil {
		return nil
	}
	out := make([]AdminPanelInspect, len(r.admin))
	for i, p := range r.admin {
		out[i] = cloneAdminPanel(p)
	}
	return out
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return slices.Clone(s)
}

func cloneAdminPanel(p AdminPanelInspect) AdminPanelInspect {
	p.Resources = nonNil(p.Resources)
	for i := range p.Resources {
		p.Resources[i] = cloneAdminResource(p.Resources[i])
	}
	p.Pages = nonNil(p.Pages)
	p.Widgets = nonNil(p.Widgets)
	p.Plugins = slices.Clone(p.Plugins)
	p.Permissions = nonNil(p.Permissions)
	p.Routes = nonNil(p.Routes)
	p.Diagnostics = nonNil(p.Diagnostics)
	return p
}

func cloneAdminResource(r AdminResourceInspect) AdminResourceInspect {
	r.Fields = nonNil(r.Fields)
	for i := range r.Fields {
		f := &r.Fields[i]
		f.Visibility, f.DependsOn, f.Options = nonNil(f.Visibility), nonNil(f.DependsOn), nonNil(f.Options)
	}
	r.Filters, r.Lenses, r.Relations, r.Pages = nonNil(r.Filters), nonNil(r.Lenses), nonNil(r.Relations), nonNil(r.Pages)
	r.Actions = nonNil(r.Actions)
	for i := range r.Actions {
		r.Actions[i].Inputs = nonNil(r.Actions[i].Inputs)
	}
	return r
}
