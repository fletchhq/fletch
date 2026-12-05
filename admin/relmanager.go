package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/live"
)

// relManager is the relation managers of one parent record on its detail
// view, or on its edit view, where only Inline relations show and child
// forms open as pages instead of modals.
type relManager struct {
	p       *Panel
	res     resourceRT
	id      string
	tab     string
	relQ    indexQuery
	attach  views.Combo
	counts  map[string]string
	edit    bool
	recount bool

	child       formHandle
	childData   *views.FormData
	childCreate bool
	childSing   string
	childRel    string
	childID     string

	del      string
	delTitle string
	delSing  string
}

func newRelManager(p *Panel, res resourceRT, id, tab string, edit bool) *relManager {
	return &relManager{p: p, res: res, id: id, tab: tab, counts: map[string]string{}, edit: edit, recount: true}
}

func (m *relManager) tabs(ctx context.Context) []relationRT {
	tabs := m.res.relationTabs(ctx)
	if m.edit {
		tabs = slices.DeleteFunc(tabs, func(r relationRT) bool { return !r.inline() })
	}
	return tabs
}

func (m *relManager) active() relationRT {
	if m.tab == "" {
		return nil
	}
	return m.res.relation(m.tab)
}

// render loads the tabs into v, the active manager with its rows, and the
// child form or delete confirmation that is open.
func (m *relManager) render(ctx context.Context, v *views.RelationView) {
	counts := m.recount
	m.recount = false
	tabs := m.tabs(ctx)
	if m.tab == "" || !slices.ContainsFunc(tabs, func(r relationRT) bool { return r.key() == m.tab }) {
		m.tab = ""
		if len(tabs) > 0 {
			m.tab = tabs[0].key()
		}
	}
	*v = views.RelationView{}
	for _, rel := range tabs {
		active := rel.key() == m.tab
		if counts || active {
			data, q, err := rel.list(ctx, m.id, m.relQueryFor(rel.key()))
			if err == nil {
				m.counts[rel.key()] = relCount(data)
				if active {
					m.relQ, v.Rel, v.On = q, data, true
					m.decorate(ctx, rel, v)
				}
			} else if active {
				v.Note = "Could not load " + strings.ToLower(rel.label()) + "."
			}
		}
		v.Tabs = append(v.Tabs, views.RelationTab{Key: rel.key(), Label: rel.label(), Count: m.counts[rel.key()], Active: active})
	}
	if m.child != nil {
		d := m.childData
		if d == nil {
			fd := m.child.data(ctx)
			d = &fd
		}
		v.Form = views.RelForm{Open: true, Data: *d}
	}
	if m.del != "" {
		v.Delete = views.RelDelete{ID: m.del, Title: m.delTitle, Singular: m.delSing}
	}
}

// decorate adds what the subject may do in the active manager.
func (m *relManager) decorate(ctx context.Context, rel relationRT, v *views.RelationView) {
	v.Rel.CreateURL = rel.createURL(ctx, m.id)
	trt, err := rel.target()
	if err != nil {
		return
	}
	kind := trt.info().kind
	if rel.children() && trt.writable() {
		v.Rel.RowEdit = m.p.can(ctx, rbac.Permission(kind+":update"))
		v.Rel.RowDelete = m.p.can(ctx, rbac.Permission(kind+":delete"))
	}
	if rel.canAttach() && m.res.canUpdate(ctx, m.id) {
		v.Attach = m.attach
		v.Attach.Field, v.Attach.Label = "attach", "Attach "+strings.ToLower(trt.info().singular)
		v.Attach.Search, v.Attach.Pick = "rel.find", "rel.attach"
	}
	if m.edit {
		v.Rel.RowActions = false
		for i := range v.Rel.Rows {
			v.Rel.Rows[i].Actions = nil
		}
	}
}

func (m *relManager) relQueryFor(tab string) indexQuery {
	if tab == m.tab {
		return m.relQ
	}
	return indexQuery{}
}

// event handles a rel.* event.
func (m *relManager) event(ctx context.Context, c *live.Ctx, name string, in eventIn) error {
	rel := m.active()
	if name != "rel.tab" && rel == nil {
		return ErrNotFound
	}
	switch name {
	case "rel.tab":
		if m.res.relation(in.Key) == nil {
			return ErrNotFound
		}
		m.tab, m.relQ, m.attach, m.child, m.childData, m.del = in.Key, indexQuery{}, views.Combo{}, nil, nil, ""
	case "rel.search":
		m.relQ.search, m.relQ.page = strings.TrimSpace(in.Q), 1
	case "rel.sort":
		m.relQ.toggleSort(in.Key, in.Add)
		m.relQ.page = 1
	case "rel.page":
		m.relQ.page = in.Page
	case "rel.find":
		if !rel.canAttach() {
			return ErrNotFound
		}
		trt, err := rel.target()
		if err != nil {
			return err
		}
		items, err := comboItems(ctx, trt, in.Q)
		if err != nil {
			return err
		}
		m.attach.Query, m.attach.Results = in.Q, items
	case "rel.attach", "rel.detach":
		fn, verb := rel.attach, "Attached"
		if name == "rel.detach" {
			fn, verb = rel.detach, "Detached"
		}
		if err := fn(ctx, m.id, in.ID); err != nil {
			m.refuse(ctx, c, rel, err)
			return nil
		}
		m.attach, m.recount = views.Combo{}, true
		toast(c, Success, verb+".")
	case "rel.create":
		return m.create(ctx, c, rel)
	case "rel.edit":
		return m.editRow(ctx, c, rel, in.ID)
	case "rel.delete":
		return m.askDelete(ctx, c, rel, in.ID)
	case "rel.deleteConfirm":
		return m.deleteRow(ctx, c, rel)
	case "rel.close":
		m.child, m.childData, m.del = nil, nil, ""
	default:
		return errors.New("admin: unknown event " + name)
	}
	return nil
}

func (m *relManager) refuse(ctx context.Context, c *live.Ctx, rel relationRT, err error) {
	if errors.Is(err, rbac.ErrForbidden) || isNotFound(err) {
		toast(c, Danger, "You cannot change "+strings.ToLower(rel.label())+" here.")
		return
	}
	slog.ErrorContext(ctx, "admin: relation change failed", "relation", rel.key(), "err", err)
	toast(c, Danger, "Could not change "+strings.ToLower(rel.label())+". Try again.")
}

// create opens the child form with the parent locked: in a modal on the
// detail view, as its own page from the edit view.
func (m *relManager) create(ctx context.Context, c *live.Ctx, rel relationRT) error {
	to := rel.createURL(ctx, m.id)
	if to == "" {
		toast(c, Danger, "You cannot add "+strings.ToLower(rel.label())+" here.")
		return nil
	}
	if m.edit {
		return c.Redirect(to)
	}
	trt, err := rel.target()
	if err != nil {
		return err
	}
	fp, err := m.p.parseFormParent(ctx, trt, m.res.info().slug+"."+rel.key()+"."+m.id)
	if err != nil {
		m.refuse(ctx, c, rel, err)
		return nil
	}
	h, err := trt.openForm(ctx, "", fp)
	if err != nil {
		m.refuse(ctx, c, rel, err)
		return nil
	}
	m.child, m.childData, m.childCreate, m.childSing, m.childRel, m.childID = h, nil, true, trt.info().singular, rel.key(), ""
	return nil
}

// member checks that id is a child of the parent and records a refusal.
func (m *relManager) member(ctx context.Context, c *live.Ctx, rel relationRT, verb, id string) (resourceRT, bool) {
	trt, err := rel.target()
	if err != nil || !rel.children() {
		return nil, false
	}
	if err := rel.member(ctx, m.id, id); err != nil {
		k := trt.info().kind
		m.p.recordDenied(ctx, auditEvent("admin."+k+"."+verb, k+"/"+id, m.p.id))
		m.refuse(ctx, c, rel, err)
		return nil, false
	}
	return trt, true
}

func (m *relManager) editRow(ctx context.Context, c *live.Ctx, rel relationRT, id string) error {
	trt, ok := m.member(ctx, c, rel, "update", id)
	if !ok {
		return nil
	}
	if m.edit {
		return c.Redirect(m.p.prefix + "/" + trt.info().slug + "/" + url.PathEscape(id) + "/edit")
	}
	h, err := trt.openForm(ctx, id, nil)
	if err != nil {
		m.refuse(ctx, c, rel, err)
		return nil
	}
	m.child, m.childData, m.childCreate, m.childSing, m.childRel, m.childID = h, nil, false, trt.info().singular, rel.key(), id
	return nil
}

func (m *relManager) askDelete(ctx context.Context, c *live.Ctx, rel relationRT, id string) error {
	trt, ok := m.member(ctx, c, rel, "delete", id)
	if !ok {
		return nil
	}
	if err := trt.authorizeRow(ctx, id, rbac.Permission(trt.info().kind+":delete")); err != nil {
		k := trt.info().kind
		m.p.recordDenied(ctx, auditEvent("admin."+k+".delete", k+"/"+id, m.p.id))
		m.refuse(ctx, c, rel, err)
		return nil
	}
	title, _, _ := trt.titleOf(ctx, id)
	m.del, m.delTitle, m.delSing = id, title, trt.info().singular
	return nil
}

func (m *relManager) deleteRow(ctx context.Context, c *live.Ctx, rel relationRT) error {
	id := m.del
	m.del = ""
	if id == "" {
		return nil
	}
	trt, ok := m.member(ctx, c, rel, "delete", id)
	if !ok {
		return nil
	}
	switch err := trt.deleteRow(ctx, id); {
	case errors.Is(err, errStillReferenced):
		toast(c, Danger, "This "+strings.ToLower(trt.info().singular)+" is still referenced and was not deleted.")
	case err != nil:
		m.refuse(ctx, c, rel, err)
	default:
		m.recount = true
		toast(c, Success, trt.info().singular+" deleted.")
	}
	return nil
}

// childEvent runs a form event on the open child form; a save that
// succeeds closes it. Saving an edit checks again that the child belongs to
// the parent, as a confirmed delete does.
func (m *relManager) childEvent(ctx context.Context, c *live.Ctx, name string, payload json.RawMessage) error {
	if m.child == nil {
		return ErrNotFound
	}
	if name == "form.save" && !m.childCreate {
		rel := m.res.relation(m.childRel)
		if rel == nil {
			return ErrNotFound
		}
		if _, ok := m.member(ctx, c, rel, "update", m.childID); !ok {
			m.child, m.childData, m.recount = nil, nil, true
			return nil
		}
	}
	data, to, err := m.p.formEvent(ctx, c, m.child, name, payload)
	if data != nil {
		m.childData = data
	}
	if err != nil || to == "" {
		return err
	}
	verb := " saved."
	if m.childCreate {
		verb = " created."
	}
	toast(c, Success, m.childSing+verb)
	m.child, m.childData, m.recount = nil, nil, true
	return nil
}
