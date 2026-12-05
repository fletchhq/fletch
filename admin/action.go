package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/admin/internal/views"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/quiver"
)

// Result is what an action returns to the user.
type Result interface{ result() }

type toastResult struct{ msg string }
type redirectResult struct{ url string }
type refreshResult struct{}

func (toastResult) result()    {}
func (redirectResult) result() {}
func (refreshResult) result()  {}

// Toast shows msg after the action.
func Toast(msg string) Result { return toastResult{msg} }

// Toastf is Toast with fmt.Sprintf.
func Toastf(format string, args ...any) Result { return toastResult{fmt.Sprintf(format, args...)} }

// Redirect sends the user to a same-origin path after the action.
func Redirect(url string) Result { return redirectResult{url} }

// Refresh reloads the current view after the action.
func Refresh() Result { return refreshResult{} }

// RunInfo identifies one run of an action. ID is minted when the dialog
// opens, so a double submit finds the first run; pass it to services as an
// idempotency key.
type RunInfo struct {
	ID string
}

type actionMode int

const (
	modeRow actionMode = 1 << iota
	modeBulk
)

// ActionDef is a row or bulk action of a resource over T keyed by ID. Build
// one with Action.
type ActionDef[T any, ID comparable] interface {
	actionMeta() *actionMeta
	available(ctx context.Context, row *T) bool
	newInput() any
	decode(ctx context.Context, p *Panel, env *renderEnv, raw map[string][]string, in any) *FieldErrors
	fields(env *renderEnv, raw map[string][]string, errs map[string]string) []views.FormField
	defaults() map[string][]string
	searchInput(name string) func(p *Panel) (resourceRT, error)
	auditInputs(raw map[string][]string) map[string]any
	validate(ctx context.Context, rows []*T, in any) error
	run(ctx context.Context, rows []*T, in any, info RunInfo) (Result, error)
	enqueue(ctx context.Context, ids []ID, in any, info RunInfo) (quiver.JobArgs, error)
}

type actionMeta struct {
	key, label    string
	can           rbac.Permission
	mode          actionMode
	confirm       string
	confirmBody   string
	destructive   bool
	transactional bool
	queued        bool
	jobKind       string
	hasInputs     bool
	inputs        []string
	timeout       time.Duration
	// trash is the scope the action's rows load from: live rows for every
	// action but the trash actions of WithSoftDeletes.
	trash nock.TrashScope
	// useTx runs the action in the panel's transaction when it has one,
	// without requiring one as Transactional does.
	useTx bool
	errs  []error
}

func (m *actionMeta) perm(kind string) rbac.Permission {
	if m.can != "" {
		return m.can
	}
	return rbac.Permission(kind + ":" + m.key)
}

// ActionBuilder defines an action. Its permission defaults to
// "<kind>:<key>"; When narrows the rows it applies to. Every run is
// authorized against each row and audited as admin.<kind>.<key>.
type ActionBuilder[T any, ID comparable, In any] struct {
	m        actionMeta
	when     func(context.Context, *T) bool
	inputs   []*Input[In]
	validFn  func(ctx context.Context, rows []*T, in *In) error
	fn       func(ctx context.Context, rows []*T, in In, run RunInfo) (Result, error)
	queueFn  func(ctx context.Context, ids []ID, in In, run RunInfo) (quiver.JobArgs, error)
	finalErr bool
}

// Action starts an action definition. It is a row action unless Bulk or
// Both says otherwise.
func Action[T any, ID comparable, In any](key, label string) *ActionBuilder[T, ID, In] {
	a := &ActionBuilder[T, ID, In]{m: actionMeta{key: key, label: label, mode: modeRow, timeout: 10 * time.Second}}
	if !keyRE.MatchString(key) {
		a.m.errs = append(a.m.errs, fmt.Errorf("action key %q must be lower case letters, digits, - and _", key))
	}
	return a
}

// Row offers the action on one record at a time. It is the default.
func (a *ActionBuilder[T, ID, In]) Row() *ActionBuilder[T, ID, In] { a.m.mode = modeRow; return a }

// Bulk offers the action on the rows selected in the index.
func (a *ActionBuilder[T, ID, In]) Bulk() *ActionBuilder[T, ID, In] { a.m.mode = modeBulk; return a }

// Both offers the action on one record and on a selection.
func (a *ActionBuilder[T, ID, In]) Both() *ActionBuilder[T, ID, In] {
	a.m.mode = modeRow | modeBulk
	return a
}

// Can overrides the permission the action needs.
func (a *ActionBuilder[T, ID, In]) Can(perm rbac.Permission) *ActionBuilder[T, ID, In] {
	a.m.can = perm
	return a
}

// When offers the action only for rows where fn is true; it is checked
// again when the action runs.
func (a *ActionBuilder[T, ID, In]) When(fn func(ctx context.Context, row *T) bool) *ActionBuilder[T, ID, In] {
	a.when = fn
	return a
}

// Form sets the typed inputs of the action's dialog.
func (a *ActionBuilder[T, ID, In]) Form(inputs ...*Input[In]) *ActionBuilder[T, ID, In] {
	a.inputs = append(a.inputs, inputs...)
	return a
}

// Validate checks the input against the target rows before the action
// runs; return FieldError to mark an input.
func (a *ActionBuilder[T, ID, In]) Validate(fn func(ctx context.Context, rows []*T, in *In) error) *ActionBuilder[T, ID, In] {
	a.validFn = fn
	return a
}

// Confirm asks for confirmation with a title and an optional body before
// running.
func (a *ActionBuilder[T, ID, In]) Confirm(title string, body ...string) *ActionBuilder[T, ID, In] {
	a.m.confirm = title
	a.m.confirmBody = strings.Join(body, " ")
	return a
}

// Destructive styles the action as dangerous.
func (a *ActionBuilder[T, ID, In]) Destructive() *ActionBuilder[T, ID, In] {
	a.m.destructive = true
	return a
}

// Transactional runs the action in the panel's transaction, so its writes,
// a queued job where the queue supports it, and its audit event commit
// together.
func (a *ActionBuilder[T, ID, In]) Transactional() *ActionBuilder[T, ID, In] {
	a.m.transactional = true
	return a
}

// Timeout bounds a synchronous run; default 10s.
func (a *ActionBuilder[T, ID, In]) Timeout(d time.Duration) *ActionBuilder[T, ID, In] {
	a.m.timeout = d
	return a
}

// Run sets what a synchronous action does.
func (a *ActionBuilder[T, ID, In]) Run(fn func(ctx context.Context, rows []*T, in In, run RunInfo) (Result, error)) *ActionBuilder[T, ID, In] {
	a.fn = fn
	return a
}

// Queue makes the action asynchronous: fn returns the job to enqueue. The
// job carries the run, so admin.Progress inside it updates the user's run
// tray, and its outcome becomes a toast.
func (a *ActionBuilder[T, ID, In]) Queue(fn func(ctx context.Context, ids []ID, in In, run RunInfo) (quiver.JobArgs, error)) *ActionBuilder[T, ID, In] {
	a.queueFn = fn
	a.m.queued = true
	return a
}

// JobKind declares the kind of the job Queue returns. A run whose job has
// another kind fails before it is enqueued, and fletch check (W0702)
// verifies the app handles the kind.
func (a *ActionBuilder[T, ID, In]) JobKind(kind string) *ActionBuilder[T, ID, In] {
	a.m.jobKind = kind
	return a
}

func (a *ActionBuilder[T, ID, In]) actionMeta() *actionMeta {
	if !a.finalErr {
		a.finalErr = true
		switch {
		case a.fn == nil && a.queueFn == nil:
			a.m.errs = append(a.m.errs, fmt.Errorf("action %q has no Run or Queue", a.m.key))
		case a.fn != nil && a.queueFn != nil:
			a.m.errs = append(a.m.errs, fmt.Errorf("action %q has both Run and Queue", a.m.key))
		case a.m.jobKind != "" && a.queueFn == nil:
			a.m.errs = append(a.m.errs, fmt.Errorf("action %q has JobKind without Queue", a.m.key))
		}
		names := map[string]bool{}
		for _, in := range a.inputs {
			if in == nil {
				a.m.errs = append(a.m.errs, fmt.Errorf("action %q has a nil input", a.m.key))
				continue
			}
			a.m.errs = append(a.m.errs, in.errs...)
			if names[in.name] {
				a.m.errs = append(a.m.errs, fmt.Errorf("action %q: duplicate input %q", a.m.key, in.name))
			}
			names[in.name] = true
			a.m.inputs = append(a.m.inputs, in.name)
		}
		a.m.hasInputs = len(a.inputs) > 0
	}
	return &a.m
}

func (a *ActionBuilder[T, ID, In]) available(ctx context.Context, row *T) bool {
	return a.when == nil || a.when(ctx, row)
}

func (a *ActionBuilder[T, ID, In]) newInput() any { return new(In) }

func (a *ActionBuilder[T, ID, In]) defaults() map[string][]string {
	out := map[string][]string{}
	for _, in := range a.inputs {
		if in.def != "" {
			out[in.name] = []string{in.def}
		}
	}
	return out
}

func (a *ActionBuilder[T, ID, In]) decode(ctx context.Context, p *Panel, env *renderEnv, raw map[string][]string, x any) *FieldErrors {
	in := x.(*In)
	errs := &FieldErrors{}
	for _, inp := range a.inputs {
		if _, err := inp.decode(ctx, p, env, first(raw[inp.name]), in); err != nil {
			errs.Add(inp.name, err.Error())
		}
	}
	if errs.Len() > 0 {
		return errs
	}
	for _, inp := range a.inputs {
		for _, fn := range inp.validators {
			if err := fn(ctx, in); err != nil {
				errs.Add(inp.name, err.Error())
			}
		}
	}
	if errs.Len() > 0 {
		return errs
	}
	return nil
}

func (a *ActionBuilder[T, ID, In]) fields(env *renderEnv, raw map[string][]string, errs map[string]string) []views.FormField {
	out := make([]views.FormField, 0, len(a.inputs))
	for _, in := range a.inputs {
		out = append(out, in.formField(env, raw[in.name], errs[in.name]))
	}
	return out
}

func (a *ActionBuilder[T, ID, In]) searchInput(name string) func(p *Panel) (resourceRT, error) {
	for _, in := range a.inputs {
		if in.name == name {
			return in.target
		}
	}
	return nil
}

func (a *ActionBuilder[T, ID, In]) auditInputs(raw map[string][]string) map[string]any {
	out := map[string]any{}
	for _, in := range a.inputs {
		if in.auditValue {
			out[in.name] = first(raw[in.name])
		}
	}
	return out
}

func (a *ActionBuilder[T, ID, In]) validate(ctx context.Context, rows []*T, x any) error {
	if a.validFn == nil {
		return nil
	}
	return a.validFn(ctx, rows, x.(*In))
}

func (a *ActionBuilder[T, ID, In]) run(ctx context.Context, rows []*T, x any, info RunInfo) (Result, error) {
	return a.fn(ctx, rows, *x.(*In), info)
}

func (a *ActionBuilder[T, ID, In]) enqueue(ctx context.Context, ids []ID, x any, info RunInfo) (quiver.JobArgs, error) {
	args, err := a.queueFn(ctx, ids, *x.(*In), info)
	if err == nil && args != nil && a.m.jobKind != "" && args.Kind() != a.m.jobKind {
		return nil, fmt.Errorf("admin: action %q queued a %q job, but declares JobKind %q", a.m.key, args.Kind(), a.m.jobKind)
	}
	return args, err
}

func newRunID() string {
	var b [12]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// errActionUnavailable means When ruled the action out for the row.
var errActionUnavailable = errors.New("admin: action is not available for this record")

func (rt *resRT[T, ID]) actionDef(key string) ActionDef[T, ID] {
	for _, a := range rt.actions {
		if a.actionMeta().key == key {
			return a
		}
	}
	return nil
}

// runAction runs a row action that has no inputs from a plain POST, for
// pages without the action dialog.
func (rt *resRT[T, ID]) runAction(ctx context.Context, rawID, key string) (Result, error) {
	def := rt.actionDef(key)
	if def == nil {
		return nil, ErrNotFound
	}
	am := def.actionMeta()
	if am.mode&modeRow == 0 || am.queued || am.hasInputs {
		return nil, ErrNotFound
	}
	perm := am.perm(rt.m.kind)
	ev := audit.Event{Action: "admin." + rt.m.kind + "." + am.key, Resource: rt.m.kind + "/" + rawID, Metadata: map[string]any{"panel": rt.p.id}}
	if err := rt.p.require(ctx, perm, nil); err != nil {
		rt.p.recordDenied(ctx, ev)
		return nil, err
	}
	id, row, _, err := rt.findIn(ctx, rawID, am.trash)
	if err != nil {
		return nil, err
	}
	ev.Resource = rt.m.kind + "/" + rt.formatID(id)
	if err := rt.p.require(ctx, perm, row); err != nil {
		rt.p.recordDenied(ctx, ev)
		return nil, err
	}
	if !def.available(ctx, row) {
		rt.p.recordDenied(ctx, ev)
		return nil, errActionUnavailable
	}
	info := RunInfo{ID: newRunID()}
	ev.Metadata["run"] = info.ID
	ev.Outcome = audit.Success
	ctx, cancel := context.WithTimeout(ctx, am.timeout)
	defer cancel()
	var res Result
	exec := func(ctx context.Context) error {
		var err error
		res, err = def.run(ctx, []*T{row}, def.newInput(), info)
		return err
	}
	if am.transactional || am.useTx {
		err = rt.p.mutate(ctx, &ev, exec)
	} else {
		err = rt.p.mutateNoTx(ctx, &ev, exec)
	}
	return res, err
}

// actionTarget is what an action dialog runs on: one row, the selected
// rows, or every row matching the index query, resolved on the server when
// the action runs.
type actionTarget struct {
	row string
	ids []string
	all *indexQuery
	// within, when set, is checked before the rows load: a related row's
	// action needs the row to stay in its parent's relation.
	within func(ctx context.Context) error
}

// actionState is an open action dialog. The generic resource fills its
// functions, so the views handle every action alike.
type actionState struct {
	res     resourceRT
	key     string
	run     string
	draft   map[string][]string
	errs    map[string]string
	formErr string
	combos  map[string]views.Combo
	done    bool
	modal   func(ctx context.Context, st *actionState) views.ActionModal
	submit  func(ctx context.Context, st *actionState) (actionOutcome, error)
	search  func(ctx context.Context, field, term string) ([]views.ComboItem, error)
}

// actionOutcome is a finished submit: the result of a synchronous run, or
// the record of a queued one.
type actionOutcome struct {
	result Result
	queued *RunRecord
	again  bool
}

func (rt *resRT[T, ID]) openAction(ctx context.Context, key string, t actionTarget) (*actionState, error) {
	def := rt.actionDef(key)
	if def == nil {
		return nil, ErrNotFound
	}
	am := def.actionMeta()
	perm := am.perm(rt.m.kind)
	ev := audit.Event{Action: "admin." + rt.m.kind + "." + am.key, Resource: rt.m.kind, Metadata: map[string]any{"panel": rt.p.id}}
	switch {
	case t.row != "" && am.mode&modeRow == 0, t.row == "" && am.mode&modeBulk == 0:
		return nil, ErrNotFound
	case t.row == "" && len(t.ids) == 0 && t.all == nil:
		return nil, errors.New("admin: nothing is selected")
	}
	if err := rt.p.require(ctx, perm, nil); err != nil {
		rt.p.recordDenied(ctx, ev)
		return nil, err
	}
	targets := ""
	if t.row != "" {
		_, row, _, err := rt.findIn(ctx, t.row, am.trash)
		if err != nil {
			return nil, err
		}
		if err := rt.p.require(ctx, perm, row); err != nil || !def.available(ctx, row) {
			ev.Resource = rt.m.kind + "/" + t.row
			rt.p.recordDenied(ctx, ev)
			if err == nil {
				err = errActionUnavailable
			}
			return nil, err
		}
		targets = rt.r.title(row)
	} else if t.all != nil {
		targets = "Every " + strings.ToLower(rt.m.singular) + " matching the current filters"
	} else {
		targets = strconv.Itoa(len(t.ids)) + " " + strings.ToLower(pluralize(len(t.ids), rt.m.singular, rt.m.plural))
	}
	st := &actionState{res: rt, key: key, run: newRunID(), draft: def.defaults(), errs: map[string]string{}, combos: map[string]views.Combo{}}
	env := rt.env(false)
	st.modal = func(ctx context.Context, st *actionState) views.ActionModal {
		m := views.ActionModal{
			Open: !st.done, Key: key, Resource: rt.m.slug, Run: st.run, Title: am.label, Body: am.confirmBody,
			Targets: targets, Submit: am.label, Destructive: am.destructive, Queued: am.queued, Error: st.formErr,
		}
		if am.confirm != "" {
			m.Title = am.confirm
		}
		m.Fields = def.fields(env, st.draft, st.errs)
		for i := range m.Fields {
			if c, ok := st.combos[m.Fields[i].Name]; ok {
				c.Search, c.Pick = "action.search", "action.pick"
				c.Field, c.Label, c.Value = m.Fields[i].Name, m.Fields[i].Label, m.Fields[i].Value
				m.Fields[i].Combo = c
				if c.Value != "" {
					if fn := def.searchInput(c.Field); fn != nil {
						if trt, err := fn(rt.p); err == nil {
							m.Fields[i].Combo.Text, _, _ = trt.titleOf(ctx, c.Value)
						}
					}
				}
			} else if m.Fields[i].Kind == kindBelongsTo && m.Fields[i].Value != "" {
				if fn := def.searchInput(m.Fields[i].Name); fn != nil {
					if trt, err := fn(rt.p); err == nil {
						m.Fields[i].Combo.Text, _, _ = trt.titleOf(ctx, m.Fields[i].Value)
					}
				}
			}
		}
		return m
	}
	st.search = func(ctx context.Context, field, term string) ([]views.ComboItem, error) {
		fn := def.searchInput(field)
		if fn == nil {
			return nil, ErrNotFound
		}
		trt, err := fn(rt.p)
		if err != nil {
			return nil, err
		}
		return comboItems(ctx, trt, term)
	}
	st.submit = func(ctx context.Context, st *actionState) (actionOutcome, error) {
		return rt.submitAction(ctx, def, t, st)
	}
	return st, nil
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}

// errBulkTooBig means a synchronous bulk action targets more rows than
// WithBulkLimit allows.
var errBulkTooBig = errors.New("admin: too many records for one action")

// rowsFor loads the rows of a run through the repository, so its scope
// applies, and checks the action against each.
func (rt *resRT[T, ID]) rowsFor(ctx context.Context, def ActionDef[T, ID], t actionTarget, limit int) ([]*T, []ID, error) {
	am := def.actionMeta()
	perm := am.perm(rt.m.kind)
	if t.within != nil {
		if err := t.within(ctx); err != nil {
			return nil, nil, err
		}
	}
	var rows []*T
	var ids []ID
	add := func(id ID, row *T) error {
		if err := rt.p.require(ctx, perm, row); err != nil {
			return err
		}
		if !def.available(ctx, row) {
			return errActionUnavailable
		}
		rows, ids = append(rows, row), append(ids, id)
		return nil
	}
	switch {
	case t.row != "":
		id, row, _, err := rt.findIn(ctx, t.row, am.trash)
		if err != nil {
			return nil, nil, err
		}
		return rows, ids, add(id, row)
	case t.all != nil:
		pr := rt.prepare(ctx, *t.all, indexOpts{})
		lq := pr.lq
		lq.Trash = am.trash
		lq.PerPage = 100
		for lq.Page = 1; ; lq.Page++ {
			page, err := rt.r.repo.List(ctx, lq)
			if err != nil {
				return nil, nil, err
			}
			for i := range page.Items {
				if len(rows) == limit {
					return nil, nil, errBulkTooBig
				}
				row := &page.Items[i]
				if err := add(rt.r.key(row), row); err != nil {
					return nil, nil, err
				}
			}
			if !page.HasNext || len(page.Items) == 0 {
				break
			}
		}
	default:
		if len(t.ids) > limit {
			return nil, nil, errBulkTooBig
		}
		for _, raw := range t.ids {
			id, row, _, err := rt.findIn(ctx, raw, am.trash)
			if err != nil {
				return nil, nil, err
			}
			if err := add(id, row); err != nil {
				return nil, nil, err
			}
		}
	}
	return rows, ids, nil
}

func (rt *resRT[T, ID]) submitAction(ctx context.Context, def ActionDef[T, ID], t actionTarget, st *actionState) (actionOutcome, error) {
	p, am := rt.p, def.actionMeta()
	env := rt.env(false)
	ev := audit.Event{Action: "admin." + rt.m.kind + "." + am.key, Resource: rt.m.kind, Metadata: map[string]any{"panel": p.id, "run": st.run}}
	if t.row != "" {
		ev.Resource = rt.m.kind + "/" + t.row
	}
	if prev, err := p.state.Run(ctx, st.run); err == nil {
		return actionOutcome{again: true, queued: queuedOf(prev, am.queued)}, nil
	}
	in := def.newInput()
	if fe := def.decode(ctx, p, env, st.draft, in); fe != nil {
		st.errs, st.formErr = fe.Fields(), "Check the highlighted fields."
		return actionOutcome{}, nil
	}
	limit := p.bulkMax
	if am.queued {
		limit = p.exportMax
	}
	rows, ids, err := rt.rowsFor(ctx, def, t, limit)
	if err != nil {
		switch {
		case errors.Is(err, errBulkTooBig):
			st.formErr = fmt.Sprintf("This action runs on at most %s records at once. Select fewer.", groupDigits(strconv.Itoa(limit)))
			return actionOutcome{}, nil
		case errors.Is(err, rbac.ErrForbidden), errors.Is(err, errActionUnavailable), isNotFound(err):
			p.recordDenied(ctx, ev)
			st.formErr = "You cannot run this action on every selected record."
			return actionOutcome{}, err
		}
		return actionOutcome{}, err
	}
	if err := def.validate(ctx, rows, in); err != nil {
		var fe *FieldErrors
		if errors.As(err, &fe) {
			st.errs, st.formErr = fe.Fields(), "Check the highlighted fields."
			return actionOutcome{}, nil
		}
		st.formErr = err.Error()
		return actionOutcome{}, nil
	}
	rec := RunRecord{ID: st.run, Panel: p.id, Resource: rt.m.slug, Action: am.key, Subject: Actor(ctx), State: RunRunning, RunProgress: RunProgress{Total: len(rows)}}
	idText := make([]string, 0, min(len(ids), 100))
	for _, id := range ids[:min(len(ids), 100)] {
		idText = append(idText, rt.formatID(id))
	}
	ev.Metadata["ids"], ev.Metadata["count"] = idText, len(ids)
	if len(def.fields(env, nil, nil)) > 0 {
		var names []string
		for _, f := range def.fields(env, nil, nil) {
			names = append(names, f.Name)
		}
		ev.Metadata["inputs"] = names
		if vals := def.auditInputs(st.draft); len(vals) > 0 {
			ev.Metadata["values"] = vals
		}
	}
	ev.Outcome = audit.Success
	info := RunInfo{ID: st.run}

	if am.queued {
		rec.State = RunQueued
		return rt.queueRun(ctx, def, st, &ev, rec, ids, in)
	}
	got, created, err := p.state.BeginRun(ctx, rec)
	if err != nil {
		return actionOutcome{}, err
	}
	if !created {
		return actionOutcome{again: true, queued: queuedOf(got, am.queued)}, nil
	}
	st.done = true

	ctx, cancel := context.WithTimeout(ctx, am.timeout)
	defer cancel()
	var res Result
	exec := func(ctx context.Context) error {
		var err error
		res, err = def.run(ctx, rows, in, info)
		return err
	}
	if am.transactional || am.useTx {
		err = p.mutate(ctx, &ev, exec)
	} else {
		err = p.mutateNoTx(ctx, &ev, exec)
	}
	if err != nil {
		var fe *FieldErrors
		if errors.As(err, &fe) {
			st.done, st.errs, st.formErr = false, fe.Fields(), "Check the highlighted fields."
			p.updateRun(ctx, st.run, RunUpdate{State: RunFailed, Error: fe.Error()})
			st.run = newRunID()
			return actionOutcome{}, nil
		}
		p.updateRun(ctx, st.run, RunUpdate{State: RunFailed, Error: "failed"})
		st.done, st.run = false, newRunID()
		st.formErr = "The action failed. Try again."
		if am.transactional || am.useTx && p.hasTx() {
			st.formErr = "The action failed and nothing was changed. Try again."
		}
		return actionOutcome{}, err
	}
	p.updateRun(ctx, st.run, RunUpdate{State: RunSucceeded, Result: resultText(res), Progress: &RunProgress{Done: len(rows), Total: len(rows)}})
	return actionOutcome{result: res}, nil
}

var errRunExists = errors.New("admin: the run already exists")

// queueRun records a queued run and enqueues its job. On a queue that takes
// the panel's transaction, the run, the job, the action's writes, and the
// audit event commit together. On one that does not, the job is enqueued
// before the transaction commits, so a failed enqueue rolls the action's
// writes back and leaves only a failed run; RunMiddleware waits for the run
// to commit before the job starts. Without a transaction the job is enqueued
// after the writes. Either way the run is audited once the queue has the job.
func (rt *resRT[T, ID]) queueRun(ctx context.Context, def ActionDef[T, ID], st *actionState, ev *audit.Event, rec RunRecord, ids []ID, in any) (actionOutcome, error) {
	p, am := rt.p, def.actionMeta()
	info := RunInfo{ID: rec.ID}
	var existing RunRecord
	begin := func(ctx context.Context) (quiver.EnqueueItem, error) {
		got, created, err := p.state.BeginRun(ctx, rec)
		if err != nil {
			return quiver.EnqueueItem{}, err
		}
		if !created {
			existing = got
			return quiver.EnqueueItem{}, errRunExists
		}
		args, err := def.enqueue(ctx, ids, in, info)
		if err != nil {
			return quiver.EnqueueItem{}, err
		}
		return quiver.NewEnqueueItem(args, RunMeta(info)...), nil
	}
	var late *quiver.EnqueueItem
	var err error
	outside, fallbackFailed := false, false
	inTx := am.transactional && p.hasTx()
	if inTx {
		err = p.runTx(ctx, func(ctx context.Context, tx any) error {
			item, err := begin(ctx)
			if err != nil {
				return err
			}
			if _, err := p.queue.EnqueueRawTx(ctx, tx, item); err != nil {
				if !errors.Is(err, quiver.ErrNoTx) {
					return err
				}
				if _, err := p.queue.EnqueueRaw(ctx, item); err != nil {
					fallbackFailed = true
					return err
				}
				outside = true
				return nil
			}
			if p.txRec != nil {
				return audit.Record(audit.WithRecorder(ctx, p.txRec(tx)), *ev)
			}
			return nil
		})
	} else {
		var item quiver.EnqueueItem
		if item, err = begin(ctx); err == nil {
			late = &item
		}
	}
	if errors.Is(err, errRunExists) {
		return actionOutcome{again: true, queued: &existing}, nil
	}
	if err == nil && late != nil {
		outside = true
		_, err = p.queue.EnqueueRaw(ctx, *late)
	}
	if err != nil {
		p.recordFailure(ctx, *ev)
		if fallbackFailed {
			_, _, _ = p.state.BeginRun(ctx, rec)
		}
		if _, rerr := p.state.Run(ctx, rec.ID); rerr == nil {
			p.updateRun(ctx, rec.ID, RunUpdate{State: RunFailed, Error: "could not queue the action"})
		}
		st.run, st.formErr = newRunID(), "Could not queue the action. Try again."
		return actionOutcome{}, err
	}
	switch {
	case outside:
		p.recordOutside(ctx, *ev)
	case p.txRec == nil:
		p.recordAfter(ctx, *ev)
	}
	st.done = true
	got, _ := p.state.Run(ctx, rec.ID)
	return actionOutcome{queued: &got}, nil
}

func queuedOf(r RunRecord, queued bool) *RunRecord {
	if !queued {
		return nil
	}
	return &r
}

func resultText(r Result) string {
	if t, ok := r.(toastResult); ok {
		return t.msg
	}
	return ""
}
