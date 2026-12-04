package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth/rbac"
)

// Result is what an action returns to the user.
type Result interface{ result() }

type toastResult struct{ msg string }
type redirectResult struct{ url string }

func (toastResult) result()    {}
func (redirectResult) result() {}

// Toast shows msg after the action.
func Toast(msg string) Result { return toastResult{msg} }

// Toastf is Toast with fmt.Sprintf.
func Toastf(format string, args ...any) Result { return toastResult{fmt.Sprintf(format, args...)} }

// Redirect sends the user to a same-origin path after the action.
func Redirect(url string) Result { return redirectResult{url} }

// RunInfo identifies one run of an action.
type RunInfo struct {
	ID string
}

// ActionDef is a row action of a resource over T keyed by ID.
type ActionDef[T any, ID comparable] interface {
	actionMeta() *actionMeta
	available(ctx context.Context, row *T) bool
	run(ctx context.Context, rows []*T, info RunInfo) (Result, error)
}

type actionMeta struct {
	key, label    string
	can           rbac.Permission
	confirm       string
	destructive   bool
	transactional bool
	timeout       time.Duration
	errs          []error
}

func (m *actionMeta) perm(kind string) rbac.Permission {
	if m.can != "" {
		return m.can
	}
	return rbac.Permission(kind + ":" + m.key)
}

// ActionBuilder defines a row action. Its permission defaults to
// "<kind>:<key>"; When narrows the rows it applies to. Every run is
// authorized against the row and audited as admin.<kind>.<key>.
type ActionBuilder[T any, ID comparable, In any] struct {
	m    actionMeta
	when func(context.Context, *T) bool
	fn   func(ctx context.Context, rows []*T, in In, run RunInfo) (Result, error)
}

// Action starts a row action definition.
func Action[T any, ID comparable, In any](key, label string) *ActionBuilder[T, ID, In] {
	a := &ActionBuilder[T, ID, In]{m: actionMeta{key: key, label: label, timeout: 10 * time.Second}}
	if !validName(key) && !slugRE.MatchString(key) {
		a.m.errs = append(a.m.errs, fmt.Errorf("action key %q must be lower snake case", key))
	}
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

// Confirm asks for confirmation with this question before running.
func (a *ActionBuilder[T, ID, In]) Confirm(question string) *ActionBuilder[T, ID, In] {
	a.m.confirm = question
	return a
}

// Destructive styles the action as dangerous.
func (a *ActionBuilder[T, ID, In]) Destructive() *ActionBuilder[T, ID, In] {
	a.m.destructive = true
	return a
}

// Transactional runs the action in the panel's transaction, so its writes
// and its audit event commit together.
func (a *ActionBuilder[T, ID, In]) Transactional() *ActionBuilder[T, ID, In] {
	a.m.transactional = true
	return a
}

// Timeout bounds a run; default 10s.
func (a *ActionBuilder[T, ID, In]) Timeout(d time.Duration) *ActionBuilder[T, ID, In] {
	a.m.timeout = d
	return a
}

// Run sets what the action does.
func (a *ActionBuilder[T, ID, In]) Run(fn func(ctx context.Context, rows []*T, in In, run RunInfo) (Result, error)) *ActionBuilder[T, ID, In] {
	a.fn = fn
	return a
}

func (a *ActionBuilder[T, ID, In]) actionMeta() *actionMeta {
	if a.fn == nil && len(a.m.errs) == 0 {
		a.m.errs = append(a.m.errs, fmt.Errorf("action %q has no Run", a.m.key))
	}
	return &a.m
}

func (a *ActionBuilder[T, ID, In]) available(ctx context.Context, row *T) bool {
	return a.when == nil || a.when(ctx, row)
}

func (a *ActionBuilder[T, ID, In]) run(ctx context.Context, rows []*T, info RunInfo) (Result, error) {
	var in In
	return a.fn(ctx, rows, in, info)
}

func newRunID() string {
	var b [12]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// errActionUnavailable means When ruled the action out for the row.
var errActionUnavailable = errors.New("admin: action is not available for this record")

func (rt *resRT[T, ID]) runAction(ctx context.Context, rawID, key string) (Result, error) {
	var def ActionDef[T, ID]
	for _, a := range rt.r.actions {
		if a.actionMeta().key == key {
			def = a
		}
	}
	if def == nil {
		return nil, ErrNotFound
	}
	am := def.actionMeta()
	perm := am.perm(rt.m.kind)
	ev := audit.Event{Action: "admin." + rt.m.kind + "." + am.key, Resource: rt.m.kind + "/" + rawID, Metadata: map[string]any{"panel": rt.p.id}}
	if err := rt.p.require(ctx, perm, nil); err != nil {
		rt.p.recordDenied(ctx, ev)
		return nil, err
	}
	id, row, err := rt.find(ctx, rawID)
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
		res, err = def.run(ctx, []*T{row}, info)
		return err
	}
	if am.transactional {
		err = rt.p.mutate(ctx, &ev, exec)
	} else {
		err = rt.p.mutateNoTx(ctx, &ev, exec)
	}
	return res, err
}
