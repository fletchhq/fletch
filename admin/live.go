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
func (p *Panel) handleAction(ctx context.Context, c *live.Ctx, h *actionHost, name string, in eventIn, open func(key, res, row string) (*actionState, error), rerender func(c *live.Ctx) error) (done, changed bool, err error) {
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
	if cards := p.visibleMetrics(r.Context(), rt.res.info().cards); len(cards) > 0 {
		v.Cards = p.computeWidgets(r.Context(), cards, "")
	}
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

// IndexEvent handles a Live event from a resource's index page.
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
				q := st.q.clone()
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
	done, changed, err := p.handleAction(ctx, c, &st.actionHost, name, in, open, rerender)
	if done {
		if changed {
			st.clearSelection()
		}
		st.render(ctx, v)
		return err
	}
	q := st.q.clone()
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
	res     resourceRT
	id      string
	trashed bool
	csrf    string
	rel     *relManager
	actionHost
}

// MountDetail is the detail page's Live mount hook, called by the panel's
// views.
func (p *Panel) MountDetail(c *live.Ctx, v *views.DetailPage) error {
	r := c.Request()
	rt, ok := r.Context().Value(routeKey).(route)
	if !ok || rt.res == nil {
		return &live.StatusError{Code: http.StatusNotFound}
	}
	ctx := r.Context()
	st := &detailSession{res: rt.res, id: rt.id, trashed: r.URL.Query().Get("trashed") == "1", csrf: p.csrfToken(r), rel: newRelManager(p, rt.res, rt.id, r.URL.Query().Get("tab"), false)}
	if err := st.load(ctx, v); err != nil {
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

// load reads the record, its relation managers, and the action dialog.
func (st *detailSession) load(ctx context.Context, v *views.DetailPage) error {
	d, err := st.res.detail(ctx, st.id, st.trashed)
	if err != nil {
		return err
	}
	v.Data = d.data
	v.Data.CSRF = st.csrf
	st.rel.render(ctx, &v.R)
	v.Modal, v.Runs = st.modal(ctx), st.tray.items()
	return nil
}

// DetailEvent handles a Live event from a resource's detail page.
func (p *Panel) DetailEvent(c *live.Ctx, v *views.DetailPage, name string, payload json.RawMessage) error {
	st, ok := v.State.(*detailSession)
	if !ok {
		return errors.New("admin: detail not mounted")
	}
	ctx, err := p.eventContext(c)
	if err != nil {
		return err
	}
	reload := func() error {
		if err := st.load(ctx, v); err != nil {
			if isNotFound(err) || errors.Is(err, rbac.ErrForbidden) {
				return c.Redirect(p.prefix + "/" + st.res.info().slug)
			}
			return err
		}
		return nil
	}
	if isFormEvent(name) {
		if err := st.rel.childEvent(ctx, c, name, payload); err != nil {
			return err
		}
		return reload()
	}
	in, err := decodeEvent(payload)
	if err != nil {
		return err
	}
	open := func(key, res, row string) (*actionState, error) {
		switch {
		case res == "" || res == st.res.info().slug:
			return st.res.openAction(ctx, key, actionTarget{row: st.id})
		default:
			rel := st.rel.active()
			if rel == nil {
				return nil, ErrNotFound
			}
			trt, err := rel.target()
			if err != nil || trt.info().slug != res || row == "" {
				return nil, ErrNotFound
			}
			parent := st.id
			within := func(ctx context.Context) error { return rel.member(ctx, parent, row) }
			if err := within(ctx); err != nil {
				m := trt.info()
				p.recordDenied(ctx, auditEvent("admin."+m.kind+"."+key, m.kind+"/"+row, p.id))
				return nil, rbac.ErrForbidden
			}
			return trt.openAction(ctx, key, actionTarget{row: row, within: within})
		}
	}
	done, changed, err := p.handleAction(ctx, c, &st.actionHost, name, in, open, func(*live.Ctx) error { return reload() })
	if done {
		st.rel.recount = st.rel.recount || changed
		if rerr := reload(); rerr != nil {
			return rerr
		}
		return err
	}
	if !strings.HasPrefix(name, "rel.") {
		return errors.New("admin: unknown event " + name)
	}
	if err := st.rel.event(ctx, c, name, in); err != nil {
		return err
	}
	return reload()
}
