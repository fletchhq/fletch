package admin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/live"
)

const maxSelected = 1000

// eventIn is every payload field the index and detail views send.
type eventIn struct {
	Q      string              `json:"q"`
	Key    string              `json:"key"`
	Add    bool                `json:"add"`
	Page   int                 `json:"page"`
	Per    int                 `json:"per"`
	Value  string              `json:"value"`
	ID     string              `json:"id"`
	On     bool                `json:"on"`
	Name   string              `json:"name"`
	Shared bool                `json:"shared"`
	Cols   []string            `json:"cols"`
	Res    string              `json:"res"`
	Row    string              `json:"row"`
	Run    string              `json:"run"`
	Field  string              `json:"field"`
	Values map[string][]string `json:"-"`
	Raw    json.RawMessage     `json:"values"`
}

func decodeEvent(payload json.RawMessage) (eventIn, error) {
	var in eventIn
	if len(payload) == 0 {
		return in, nil
	}
	if err := json.Unmarshal(payload, &in); err != nil {
		return in, errors.New("admin: bad event payload")
	}
	if len(in.Raw) > 0 && string(in.Raw) != "null" {
		vals, err := decodeFormPayload(in.Raw)
		if err != nil {
			return in, err
		}
		in.Values = vals
	}
	return in, nil
}

// actionHost is what the index and detail sessions share: the open action
// dialog, the last one, and the run tray.
type actionHost struct {
	act  *actionState
	last *actionState
	tray runTray
}

func (h *actionHost) modal(ctx context.Context) views.ActionModal {
	if h.act == nil || h.act.done {
		return views.ActionModal{}
	}
	return h.act.modal(ctx, h.act)
}

// handleAction answers action.* and runs.poll events. done is true when
// the event was one of them; changed means the rows may have changed.
func (p *Panel) handleAction(c *live.Ctx, ctx context.Context, h *actionHost, name string, in eventIn, open func(key, res, row string) (*actionState, error), rerender func(c *live.Ctx) error) (done, changed bool, err error) {
	switch name {
	case "action.open":
		st, err := open(in.Key, in.Res, in.Row)
		if err != nil {
			if errors.Is(err, errActionUnavailable) || errors.Is(err, rbac.ErrForbidden) {
				toast(c, Danger, "You cannot run this action here.")
				return true, false, nil
			}
			return true, false, err
		}
		h.act = st
		return true, false, nil
	case "action.cancel":
		h.act = nil
		return true, false, nil
	case "action.search", "action.pick":
		if h.act == nil || h.act.done {
			return true, false, nil
		}
		cb := h.act.combos[in.Field]
		if name == "action.pick" {
			h.act.draft[in.Field] = []string{in.ID}
			delete(h.act.combos, in.Field)
			return true, false, nil
		}
		items, err := h.act.search(ctx, in.Field, in.Q)
		if err != nil {
			items = nil
		}
		cb.Query, cb.Results = in.Q, items
		h.act.combos[in.Field] = cb
		return true, false, nil
	case "action.run":
		st := h.act
		if st == nil || st.run != in.Run {
			st = h.last
		}
		if st == nil || st.run != in.Run {
			return true, false, nil
		}
		if in.Values != nil && !st.done {
			st.draft = in.Values
		}
		out, err := st.submit(ctx, st)
		if st.done {
			h.last, h.act = st, nil
		}
		if err != nil {
			if errors.Is(err, rbac.ErrForbidden) || errors.Is(err, errActionUnavailable) || isNotFound(err) {
				return true, true, nil
			}
			slog.ErrorContext(ctx, "admin: action failed", "action", st.key, "err", err)
			return true, true, nil
		}
		switch {
		case out.again:
			toast(c, Info, "This action already ran.")
		case out.queued != nil:
			label := st.key
			if am := st.res.actionLabel(st.key); am != "" {
				label = am
			}
			p.watch(c, &h.tray, *out.queued, label, rerender)
			toast(c, Info, label+" queued.")
		case out.result != nil:
			switch x := out.result.(type) {
			case toastResult:
				toast(c, Success, x.msg)
			case redirectResult:
				if strings.HasPrefix(x.url, "/") && !strings.HasPrefix(x.url, "//") {
					return true, true, c.Redirect(x.url)
				}
			}
		}
		return true, st.done, nil
	case "runs.poll":
		p.poll(c, &h.tray)
		return true, false, nil
	}
	return false, false, nil
}

// MountIndex and the other Live backend methods are called by the views;
// they are not part of the admin API.
func (p *Panel) MountIndex(c *live.Ctx, v *views.IndexPage) error {
	r := c.Request()
	rt, ok := r.Context().Value(routeKey).(route)
	if !ok || rt.res == nil {
		return &live.StatusError{Code: http.StatusNotFound}
	}
	st := &indexSession{res: rt.res, q: parseIndexQuery(r.URL.Query()), selected: map[string]bool{}}
	v.State = st
	st.render(r.Context(), v)
	return nil
}

type indexSession struct {
	res      resourceRT
	q        indexQuery
	selected map[string]bool
	all      bool
	url      string
	actionHost
}

func (st *indexSession) render(ctx context.Context, v *views.IndexPage) {
	res := st.res.index(ctx, st.q, indexOpts{selected: st.selected, all: st.all})
	st.q, st.url, v.Data = res.q, res.url, res.data
	v.Modal, v.Runs = st.modal(ctx), st.tray.items()
}

func (st *indexSession) clearSelection() {
	st.selected, st.all = map[string]bool{}, false
}

func (p *Panel) IndexEvent(c *live.Ctx, v *views.IndexPage, name string, payload json.RawMessage) error {
	st, ok := v.State.(*indexSession)
	if !ok {
		return errors.New("admin: index not mounted")
	}
	ctx, err := p.eventContext(c)
	if err != nil {
		return err
	}
	in, err := decodeEvent(payload)
	if err != nil {
		return err
	}
	rerender := func(c *live.Ctx) error {
		st.render(ctx, v)
		return nil
	}
	open := func(key, _, row string) (*actionState, error) {
		t := actionTarget{row: row}
		if row == "" {
			if st.all {
				q := st.q
				t.all = &q
			} else {
				for id := range st.selected {
					t.ids = append(t.ids, id)
				}
				slices.Sort(t.ids)
			}
		}
		return st.res.openAction(ctx, key, t)
	}
	done, changed, err := p.handleAction(c, ctx, &st.actionHost, name, in, open, rerender)
	if done {
		if changed {
			st.clearSelection()
		}
		st.render(ctx, v)
		return err
	}
	q := st.q
	m := st.res.info()
	switch name {
	case "index.search":
		q.search, q.page = strings.TrimSpace(in.Q), 1
	case "index.sort":
		q.toggleSort(in.Key, in.Add)
		q.page = 1
	case "index.page":
		q.page = in.Page
	case "index.per":
		q.per, q.page = in.Per, 1
	case "index.filter":
		if q.filters == nil {
			q.filters = map[string]string{}
		}
		if strings.TrimSpace(in.Value) == "" {
			delete(q.filters, in.Key)
		} else {
			q.filters[in.Key] = in.Value
		}
		q.page = 1
	case "index.clearFilters":
		q.filters, q.page = nil, 1
	case "index.lens":
		q.lens, q.filters, q.page = in.Key, nil, 1
	case "index.view":
		if in.ID == "" {
			q = indexQuery{per: q.per}
			break
		}
		vs, err := p.stateStore().SavedViews(ctx, p.id, m.slug, Actor(ctx))
		if err != nil {
			return err
		}
		i := slices.IndexFunc(vs, func(sv SavedView) bool { return sv.ID == in.ID })
		if i < 0 {
			return ErrNotFound
		}
		q = parseIndexQueryString(vs[i].Query)
		q.view = in.ID
	case "index.saveView":
		name := strings.TrimSpace(in.Name)
		if name == "" || utf8.RuneCountInString(name) > 80 {
			toast(c, Danger, "Name the view in 1 to 80 characters.")
			break
		}
		shared := in.Shared && p.can(ctx, rbac.Permission(m.kind+":share-view"))
		saved := q
		saved.view, saved.page = "", 0
		sv := SavedView{ID: newRunID(), Panel: p.id, Resource: m.slug, Subject: Actor(ctx), Name: name, Query: saved.values(m.perPage), Shared: shared}
		for _, col := range v.Data.ColumnChoices {
			if col.On {
				sv.Columns = append(sv.Columns, col.Key)
			}
		}
		if err := p.stateStore().SaveView(ctx, sv); err != nil {
			return err
		}
		q.view = sv.ID
		toast(c, Success, "View saved.")
	case "index.deleteView":
		vs, err := p.stateStore().SavedViews(ctx, p.id, m.slug, Actor(ctx))
		if err != nil {
			return err
		}
		i := slices.IndexFunc(vs, func(sv SavedView) bool { return sv.ID == in.ID && sv.Subject == Actor(ctx) })
		if i < 0 {
			return ErrNotFound
		}
		if err := p.stateStore().DeleteView(ctx, in.ID); err != nil {
			return err
		}
		if q.view == in.ID {
			q.view = ""
		}
	case "index.columns":
		cols := st.res.columns(ctx, in.Cols)
		if len(cols) == 0 {
			toast(c, Danger, "Keep at least one column.")
			break
		}
		if err := p.stateStore().SetColumns(ctx, p.id, m.slug, Actor(ctx), cols); err != nil {
			return err
		}
		q.view = ""
	case "index.select":
		if st.all {
			st.clearSelection()
		}
		if in.On && len(st.selected) < maxSelected {
			st.selected[in.ID] = true
		} else {
			delete(st.selected, in.ID)
		}
	case "index.selectPage":
		st.all = false
		for _, r := range v.Data.Rows {
			if in.On && len(st.selected) < maxSelected {
				st.selected[r.ID] = true
			} else {
				delete(st.selected, r.ID)
			}
		}
	case "index.selectAll":
		st.selected, st.all = map[string]bool{}, true
	case "index.clearSelection":
		st.clearSelection()
	default:
		return errors.New("admin: unknown event " + name)
	}
	if q.search != st.q.search || !mapsEqual(q.filters, st.q.filters) || q.lens != st.q.lens || q.view != st.q.view {
		st.all = false
	}
	st.q = q
	st.render(ctx, v)
	return c.PushEvent("admin:url", map[string]string{"url": st.url})
}

func parseIndexQueryString(s string) indexQuery {
	vals, _ := url.ParseQuery(s)
	return parseIndexQuery(vals)
}

func auditEvent(action, resource, panel string) audit.Event {
	return audit.Event{Action: action, Resource: resource, Metadata: map[string]any{"panel": panel}}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// columns keeps the names that are columns the subject may see, in order.
func (rt *resRT[T, ID]) columns(ctx context.Context, cols []string) []string {
	var out []string
	for _, n := range cols {
		f, ok := rt.byName[n]
		if ok && toggleable(f.meta()) && rt.canSee(ctx, f) && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

func (rt *resRT[T, ID]) actionLabel(key string) string {
	if a := rt.actionDef(key); a != nil {
		return a.actionMeta().label
	}
	return ""
}

// detailSession is the state of one Live detail view.
type detailSession struct {
	res    resourceRT
	id     string
	tab    string
	relQ   indexQuery
	attach views.Combo
	counts map[string]string
	csrf   string
	actionHost
}

func (p *Panel) MountDetail(c *live.Ctx, v *views.DetailPage) error {
	r := c.Request()
	rt, ok := r.Context().Value(routeKey).(route)
	if !ok || rt.res == nil {
		return &live.StatusError{Code: http.StatusNotFound}
	}
	ctx := r.Context()
	st := &detailSession{res: rt.res, id: rt.id, tab: r.URL.Query().Get("tab"), counts: map[string]string{}, csrf: p.csrfToken(r)}
	if err := st.load(ctx, v, true); err != nil {
		if !errors.Is(err, rbac.ErrForbidden) && !errors.Is(err, rbac.ErrUnauthenticated) && !isNotFound(err) {
			slog.ErrorContext(ctx, "admin: detail failed", "resource", rt.res.info().slug, "err", err)
		}
		if errors.Is(err, rbac.ErrForbidden) {
			m := rt.res.info()
			p.recordDenied(ctx, auditEvent("admin."+m.kind+".view", m.kind+"/"+rt.id, p.id))
		}
		return liveStatus(err)
	}
	v.State = st
	if t, ok := ctx.Value(titleKey{}).(*string); ok {
		*t = v.Data.Title
	}
	return nil
}

// load reads the record, its relation tabs, and the active tab.
func (st *detailSession) load(ctx context.Context, v *views.DetailPage, counts bool) error {
	d, err := st.res.detail(ctx, st.id)
	if err != nil {
		return err
	}
	v.Data = d.data
	v.Data.CSRF = st.csrf
	tabs := st.res.relationTabs(ctx)
	if st.tab == "" || !slices.ContainsFunc(tabs, func(r relationRT) bool { return r.key() == st.tab }) {
		st.tab = ""
		if len(tabs) > 0 {
			st.tab = tabs[0].key()
		}
	}
	v.Tabs, v.RelOn, v.Rel, v.RelNote = nil, false, views.IndexData{}, ""
	for _, rel := range tabs {
		active := rel.key() == st.tab
		if counts || active {
			data, q, err := rel.list(ctx, st.id, st.relQueryFor(rel.key()))
			if err == nil {
				st.counts[rel.key()] = relCount(data)
				if active {
					st.relQ, v.Rel, v.RelOn = q, data, true
					v.Rel.CreateURL = rel.createURL(ctx, st.id)
					if rel.canAttach() && st.res.canUpdate(ctx, st.id) {
						v.Attach = st.attach
						v.Attach.Field, v.Attach.Label = "attach", "Attach "+strings.ToLower(singularOf(rel))
						v.Attach.Search, v.Attach.Pick = "rel.find", "rel.attach"
					} else {
						v.Attach = views.Combo{}
					}
				}
			} else if active {
				v.RelNote = "Could not load " + strings.ToLower(rel.label()) + "."
			}
		}
		v.Tabs = append(v.Tabs, views.RelationTab{Key: rel.key(), Label: rel.label(), Count: st.counts[rel.key()], Active: active})
	}
	v.Modal, v.Runs = st.modal(ctx), st.tray.items()
	return nil
}

func singularOf(rel relationRT) string {
	if trt, err := rel.target(); err == nil {
		return trt.info().singular
	}
	return rel.label()
}

func (st *detailSession) relQueryFor(tab string) indexQuery {
	if tab == st.tab {
		return st.relQ
	}
	return indexQuery{}
}

func (p *Panel) DetailEvent(c *live.Ctx, v *views.DetailPage, name string, payload json.RawMessage) error {
	st, ok := v.State.(*detailSession)
	if !ok {
		return errors.New("admin: detail not mounted")
	}
	ctx, err := p.eventContext(c)
	if err != nil {
		return err
	}
	in, err := decodeEvent(payload)
	if err != nil {
		return err
	}
	reload := func(counts bool) error {
		if err := st.load(ctx, v, counts); err != nil {
			if isNotFound(err) || errors.Is(err, rbac.ErrForbidden) {
				return c.Redirect(p.path + "/" + st.res.info().slug)
			}
			return err
		}
		return nil
	}
	open := func(key, res, row string) (*actionState, error) {
		switch {
		case res == "" || res == st.res.info().slug:
			return st.res.openAction(ctx, key, actionTarget{row: st.id})
		default:
			rel := st.res.relation(st.tab)
			if rel == nil {
				return nil, ErrNotFound
			}
			trt, err := rel.target()
			if err != nil || trt.info().slug != res || row == "" {
				return nil, ErrNotFound
			}
			return trt.openAction(ctx, key, actionTarget{row: row})
		}
	}
	done, changed, err := p.handleAction(c, ctx, &st.actionHost, name, in, open, func(*live.Ctx) error { return reload(false) })
	if done {
		if rerr := reload(changed); rerr != nil {
			return rerr
		}
		return err
	}
	rel := st.res.relation(st.tab)
	switch name {
	case "rel.tab":
		if st.res.relation(in.Key) == nil {
			return ErrNotFound
		}
		st.tab, st.relQ, st.attach = in.Key, indexQuery{}, views.Combo{}
	case "rel.search":
		st.relQ.search, st.relQ.page = strings.TrimSpace(in.Q), 1
	case "rel.sort":
		st.relQ.toggleSort(in.Key, in.Add)
		st.relQ.page = 1
	case "rel.page":
		st.relQ.page = in.Page
	case "rel.find":
		if rel == nil || !rel.canAttach() {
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
		st.attach.Query, st.attach.Results = in.Q, items
	case "rel.attach", "rel.detach":
		if rel == nil {
			return ErrNotFound
		}
		fn, verb := rel.attach, "Attached"
		if name == "rel.detach" {
			fn, verb = rel.detach, "Detached"
		}
		if err := fn(ctx, st.id, in.ID); err != nil {
			if errors.Is(err, rbac.ErrForbidden) || isNotFound(err) {
				toast(c, Danger, "You cannot change "+strings.ToLower(rel.label())+" here.")
				break
			}
			slog.ErrorContext(ctx, "admin: relation change failed", "relation", rel.key(), "err", err)
			toast(c, Danger, "Could not change "+strings.ToLower(rel.label())+". Try again.")
			break
		}
		st.attach = views.Combo{}
		toast(c, Success, verb+".")
		return reload(true)
	default:
		return errors.New("admin: unknown event " + name)
	}
	return reload(false)
}
