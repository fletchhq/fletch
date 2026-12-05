package admin

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// The inspect types mirror the admin types of github.com/fletchhq/fletch/ax
// field for field, JSON tag for tag; admin does not import ax, and the root
// module decodes InspectJSON into ax.AdminPanelInspect.

type panelInspect struct {
	ID          string            `json:"id"`
	Path        string            `json:"path"`
	Access      string            `json:"access"`
	Brand       string            `json:"brand"`
	TxAudit     bool              `json:"tx_audit"`
	Resources   []resourceInspect `json:"resources"`
	Pages       []pageInspect     `json:"pages"`
	Widgets     []widgetInspect   `json:"widgets"`
	Permissions []string          `json:"permissions"`
	Routes      []string          `json:"routes"`
	Diagnostics []diagInspect     `json:"diagnostics"`
}

type labelsInspect struct {
	Singular string `json:"singular"`
	Plural   string `json:"plural"`
}

type resourceInspect struct {
	Slug           string            `json:"slug"`
	Kind           string            `json:"kind"`
	Labels         labelsInspect     `json:"labels"`
	Repo           string            `json:"repo"`
	IDType         string            `json:"id_type"`
	ReadOnly       bool              `json:"read_only"`
	Scoped         bool              `json:"scoped"`
	Unscoped       bool              `json:"unscoped"`
	RequireTxAudit bool              `json:"require_tx_audit"`
	Hidden         bool              `json:"hidden,omitempty"`
	Group          string            `json:"group,omitempty"`
	Fields         []fieldInspect    `json:"fields"`
	Filters        []filterInspect   `json:"filters"`
	Lenses         []lensInspect     `json:"lenses"`
	Relations      []relationInspect `json:"relations"`
	Actions        []actionInspect   `json:"actions"`
	Pages          []pageInspect     `json:"pages"`
}

type fieldInspect struct {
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
	Target     string   `json:"target,omitempty"`
}

type filterInspect struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Input    string `json:"input"`
	Multiple bool   `json:"multiple,omitempty"`
}

type lensInspect struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Can   string `json:"can,omitempty"`
}

type relationInspect struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Can    string `json:"can,omitempty"`
}

type actionInspect struct {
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

type pageInspect struct {
	Slug     string `json:"slug"`
	Title    string `json:"title"`
	Path     string `json:"path"`
	Record   bool   `json:"record"`
	Resource string `json:"resource,omitempty"`
	Can      string `json:"can,omitempty"`
}

type widgetInspect struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Kind     string `json:"kind"`
	Width    int    `json:"width"`
	Can      string `json:"can,omitempty"`
	Resource string `json:"resource,omitempty"`
}

type diagInspect struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Col      int    `json:"col"`
	Message  string `json:"message"`
	Hint     string `json:"hint,omitempty"`
}

// Diagnostic codes the panel reports about its own definition.
const (
	codeSensitiveNoCan  = "W0704"
	codeUnscopedRepo    = "W0708"
	codeRecordPageNoCan = "W0709"
)

// nockInspector is implemented by NockRepository.
type nockInspector interface {
	inspectRepo() (table string, scoped, unscoped bool)
}

func (r *NockRepository[T, ID]) inspectRepo() (string, bool, bool) {
	return r.table.TableName(), r.cfg.scope != nil, r.cfg.unscoped
}

// InspectJSON describes the panel as registered: its resources with their
// fields, filters, lenses, relations, actions, and record pages; custom
// pages; dashboard widgets; permissions; routes; and the W07xx
// diagnostics it finds in its own definition. fletch.MountAdmin reads it
// for `fletch ax inspect admin` and fletch check.
func (p *Panel) InspectJSON() ([]byte, error) {
	return json.Marshal(p.inspect())
}

func (p *Panel) inspect() panelInspect {
	perms := p.Permissions()
	p.mu.Lock()
	defer p.mu.Unlock()
	out := panelInspect{
		ID: p.id, Path: p.path, Access: string(p.access), Brand: p.brand.Name, TxAudit: p.txRec != nil,
		Resources: []resourceInspect{}, Pages: []pageInspect{}, Widgets: []widgetInspect{},
		Permissions: make([]string, 0, len(perms)), Routes: []string{p.path, p.prefix + "/_search"}, Diagnostics: []diagInspect{},
	}
	for _, perm := range perms {
		out.Permissions = append(out.Permissions, string(perm))
	}
	if p.imp != nil {
		out.Routes = append(out.Routes, p.prefix+impersonationExit)
	}
	for _, m := range p.widgets {
		out.Widgets = append(out.Widgets, m.inspect(""))
	}
	for _, d := range p.pages {
		pg := d.inspect(p.prefix+"/pages/"+d.slug, "")
		out.Pages = append(out.Pages, pg)
		out.Routes = append(out.Routes, pg.Path)
	}
	for _, rt := range p.resources {
		ri := rt.inspect()
		out.Resources = append(out.Resources, ri)
		base := p.prefix + "/" + ri.Slug
		out.Routes = append(out.Routes, base, base+"/export.csv", base+"/{id}")
		if !ri.ReadOnly {
			out.Routes = append(out.Routes, base+"/new", base+"/{id}/edit", base+"/{id}/delete")
		}
		if len(ri.Actions) > 0 {
			out.Routes = append(out.Routes, base+"/{id}/actions/{action}")
		}
		for _, pg := range ri.Pages {
			out.Routes = append(out.Routes, pg.Path)
		}
		for _, m := range rt.info().cards {
			out.Widgets = append(out.Widgets, m.inspect(ri.Slug))
		}
		out.Diagnostics = append(out.Diagnostics, p.resourceDiagnostics(ri)...)
	}
	return out
}

func (p *Panel) resourceDiagnostics(ri resourceInspect) []diagInspect {
	var out []diagInspect
	warn := func(code, msg, hint string) {
		out = append(out, diagInspect{Code: code, Severity: "warning", Message: msg, Hint: hint})
	}
	for _, f := range ri.Fields {
		if f.Sensitive && f.Can == "" {
			warn(codeSensitiveNoCan, fmt.Sprintf("panel %q: resource %q: Sensitive field %q has no Can, so everyone who may view the resource sees it", p.id, ri.Slug, f.Name),
				fmt.Sprintf(`add .Can("%s:see-%s") to the field`, ri.Kind, strings.ReplaceAll(f.Name, "_", "-")))
		}
	}
	if p.access != "*" && strings.HasPrefix(ri.Repo, "nock:") && !ri.Scoped && !ri.Unscoped {
		warn(codeUnscopedRepo, fmt.Sprintf("panel %q (access %q): resource %q lists every row of %s: its NockRepo has no Scope", p.id, p.access, ri.Slug, strings.TrimPrefix(ri.Repo, "nock:")),
			"add admin.Scope(...) to the NockRepo, or admin.Unscoped() when every subject of the panel may see every row")
	}
	for _, pg := range ri.Pages {
		if pg.Can == "" {
			warn(codeRecordPageNoCan, fmt.Sprintf("panel %q: record page %q of %q has no Can, so anyone who may view the record may open it", p.id, pg.Slug, ri.Slug),
				fmt.Sprintf(`add admin.Can("%s:%s") to the RecordPage`, ri.Kind, pg.Slug))
		}
	}
	return out
}

func (m actionMode) scope() string {
	switch m {
	case modeBulk:
		return "bulk"
	case modeRow | modeBulk:
		return "both"
	}
	return "row"
}

func (d *pageDef) inspect(path, resource string) pageInspect {
	return pageInspect{Slug: d.slug, Title: d.title, Path: path, Record: d.record, Resource: resource, Can: string(d.meta.can)}
}

func (m *Metric) inspect(resource string) widgetInspect {
	w := max(m.width, 1)
	return widgetInspect{Key: m.key, Label: m.label, Kind: string(m.kind), Width: w, Can: string(m.can), Resource: resource}
}

func (rt *resRT[T, ID]) inspect() resourceInspect {
	m := rt.m
	ri := resourceInspect{
		Slug: m.slug, Kind: m.kind, Labels: labelsInspect{Singular: m.singular, Plural: m.plural},
		IDType: reflect.TypeFor[ID]().String(), ReadOnly: rt.writer == nil, RequireTxAudit: m.requireTxAudit,
		Hidden: m.hidden, Group: m.group,
		Fields: []fieldInspect{}, Filters: []filterInspect{}, Lenses: []lensInspect{}, Relations: []relationInspect{},
		Actions: []actionInspect{}, Pages: []pageInspect{},
	}
	if n, ok := rt.r.repo.(nockInspector); ok {
		table, scoped, unscoped := n.inspectRepo()
		ri.Repo, ri.Scoped, ri.Unscoped = "nock:"+table, scoped, unscoped
	} else {
		ri.Repo = "custom:" + reflect.TypeOf(rt.r.repo).String()
	}
	for _, f := range rt.r.fields {
		ri.Fields = append(ri.Fields, rt.p.fieldInspect(f.meta()))
	}
	for _, f := range rt.filters {
		d := f.filterDef()
		ri.Filters = append(ri.Filters, filterInspect{Key: d.key, Label: d.label, Input: string(d.input), Multiple: d.multiple})
	}
	for _, l := range rt.r.lenses {
		ri.Lenses = append(ri.Lenses, lensInspect{Key: l.key, Label: l.label, Can: string(l.can)})
	}
	for _, rel := range rt.r.relations {
		ri.Relations = append(ri.Relations, relationInspect{Name: rel.name, Label: rel.label, Kind: rel.kind, Target: rt.p.slugOf(rel.target), Can: string(rel.can)})
	}
	for _, a := range rt.actions {
		am := a.actionMeta()
		ai := actionInspect{Key: am.key, Label: am.label, Scope: am.mode.scope(), Mode: "sync", JobKind: am.jobKind,
			Permission: string(am.perm(m.kind)), Inputs: slices.Clone(am.inputs), Transactional: am.transactional, Destructive: am.destructive}
		if am.queued {
			ai.Mode = "queued"
		}
		if ai.Inputs == nil {
			ai.Inputs = []string{}
		}
		ri.Actions = append(ri.Actions, ai)
	}
	for _, d := range m.pages {
		ri.Pages = append(ri.Pages, d.inspect(rt.basePath()+"/{id}/"+d.slug, m.slug))
	}
	return ri
}

func (p *Panel) fieldInspect(fm *fieldMeta) fieldInspect {
	fi := fieldInspect{
		Name: fm.name, Kind: fm.kind, ValueType: fm.valueType, Nullable: fm.nullable, Required: fm.required,
		Sortable: fm.sortable, Searchable: fm.searchable, Can: string(fm.can), CanEdit: string(fm.canEdit), Sensitive: fm.sensitive,
		Visibility: []string{}, DependsOn: append([]string{}, fm.dependsOn...), Options: []string{}, Target: p.slugOf(fm.target),
	}
	if fm.colName != "" {
		fi.Column = fm.colTable + "." + fm.colName
	}
	editable := fm.onForms && !fm.computed
	for _, v := range []struct {
		on   bool
		name string
	}{{fm.onIndex, "index"}, {fm.onDetail, "detail"}, {editable && !fm.createOnly, "forms"}, {editable || fm.createOnly, "create"}} {
		if v.on {
			fi.Visibility = append(fi.Visibility, v.name)
		}
	}
	for _, o := range fm.opts {
		fi.Options = append(fi.Options, o.Value)
	}
	return fi
}

// slugOf is the slug of a field's, filter's, or relation's target, or ""
// when there is none or it is not registered.
func (p *Panel) slugOf(target func(p *Panel) (resourceRT, error)) string {
	if target == nil {
		return ""
	}
	rt, err := target(p)
	if err != nil || rt == nil {
		return ""
	}
	return rt.info().slug
}
