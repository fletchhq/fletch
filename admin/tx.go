package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/nock"
)

type ctxKey int

const (
	panelKey ctxKey = iota
	txKey
	routeKey
)

var errTxDone = sql.ErrTxDone

// ErrNoTx is returned by Tx when the panel has neither WithDB nor WithTx.
var ErrNoTx = errors.New("admin: the panel has no transaction runner (WithDB or WithTx)")

func panelFrom(ctx context.Context) *Panel {
	p, _ := ctx.Value(panelKey).(*Panel)
	return p
}

func withTx(ctx context.Context, tx any) context.Context { return context.WithValue(ctx, txKey, tx) }

// CurrentTx returns the transaction of the write or action running in ctx,
// or nil.
func CurrentTx(ctx context.Context) any { return ctx.Value(txKey) }

// Exec returns the executor repositories should use: the current
// transaction when it is a nock executor, else the panel's WithDB database.
// It is nil outside a panel request or without either.
func Exec(ctx context.Context) nock.Executor {
	ctx = adminContext(ctx)
	if ex, ok := CurrentTx(ctx).(nock.Executor); ok {
		return ex
	}
	if p := panelFrom(ctx); p != nil && p.db != nil {
		return p.db
	}
	return nil
}

// Tx runs fn in the panel's transaction, or in the current one when ctx is
// already inside a write; Audit calls with the returned ctx join it.
func Tx(ctx context.Context, fn func(ctx context.Context, tx any) error) error {
	ctx = adminContext(ctx)
	if tx := CurrentTx(ctx); tx != nil {
		return fn(ctx, tx)
	}
	p := panelFrom(ctx)
	if p == nil {
		return errors.New("admin: Tx needs a panel request context")
	}
	return p.runTx(ctx, fn)
}

func (p *Panel) hasTx() bool { return p.txFn != nil || p.db != nil }

func (p *Panel) runTx(ctx context.Context, fn func(ctx context.Context, tx any) error) error {
	if p.txFn != nil {
		return p.txFn(ctx, func(ctx context.Context, tx any) error { return fn(withTx(ctx, tx), tx) })
	}
	if p.db == nil {
		return ErrNoTx
	}
	tx, err := p.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()
	if err := fn(withTx(ctx, tx), tx); err != nil {
		done = true
		if rerr := tx.Rollback(); rerr != nil && !errors.Is(rerr, errTxDone) {
			return errors.Join(err, rerr)
		}
		return err
	}
	done = true
	return tx.Commit()
}

// mutate runs fn in the panel's transaction and records ev: inside the
// transaction with WithTxAudit, so a failed audit rolls the write back and a
// failed write leaves no event; after commit otherwise.
func (p *Panel) mutate(ctx context.Context, ev *audit.Event, fn func(ctx context.Context) error) error {
	if !p.hasTx() {
		return p.mutateNoTx(ctx, ev, fn)
	}
	err := p.runTx(ctx, func(ctx context.Context, tx any) error {
		if err := fn(ctx); err != nil {
			return err
		}
		if p.txRec != nil {
			return record(ctx, p.txRec(tx), *ev)
		}
		return nil
	})
	if err != nil {
		p.recordFailure(ctx, *ev)
		return err
	}
	if p.txRec == nil {
		p.recordAfter(ctx, *ev)
	}
	return nil
}

// mutateNoTx runs fn outside a transaction, then records ev.
func (p *Panel) mutateNoTx(ctx context.Context, ev *audit.Event, fn func(ctx context.Context) error) error {
	if err := fn(ctx); err != nil {
		p.recordFailure(ctx, *ev)
		return err
	}
	p.recordOutside(ctx, *ev)
	return nil
}

// record records ev with rec. An event of an impersonated request carries
// the real user, the impersonator, as metadata impersonator_id; Actor stays
// the impersonated user.
func record(ctx context.Context, rec audit.Recorder, ev audit.Event) error {
	if imp, ok := auth.Impersonator(ctx); ok {
		ev.Metadata = maps.Clone(ev.Metadata)
		if ev.Metadata == nil {
			ev.Metadata = map[string]any{}
		}
		ev.Metadata["impersonator_id"] = imp
	}
	return audit.Record(audit.WithRecorder(ctx, rec), ev)
}

func (p *Panel) postRecorder(ctx context.Context) audit.Recorder {
	if p.rec != nil {
		return p.rec
	}
	return audit.FromContext(ctx)
}

func (p *Panel) recordAfter(ctx context.Context, ev audit.Event) {
	rec := p.postRecorder(ctx)
	if rec == nil {
		return
	}
	if err := record(ctx, rec, ev); err != nil {
		slog.ErrorContext(ctx, "admin: audit record failed after commit", "action", ev.Action, "resource", ev.Resource, "err", err)
	}
}

// recordOutside records an event that is not part of a write: to the post
// recorder, or in a transaction of its own with only WithTxAudit.
func (p *Panel) recordOutside(ctx context.Context, ev audit.Event) {
	if p.postRecorder(ctx) == nil && p.txRec != nil && p.hasTx() {
		err := p.runTx(ctx, func(ctx context.Context, tx any) error {
			return record(ctx, p.txRec(tx), ev)
		})
		if err != nil {
			slog.ErrorContext(ctx, "admin: audit record failed", "action", ev.Action, "err", err)
		}
		return
	}
	p.recordAfter(ctx, ev)
}

func (p *Panel) recordDenied(ctx context.Context, ev audit.Event) {
	ev.Outcome = audit.Denied
	p.recordOutside(ctx, ev)
}

func (p *Panel) recordFailure(ctx context.Context, ev audit.Event) {
	ev.Outcome = audit.Failure
	p.recordAfter(ctx, ev)
}

// Audit records an event for custom pages and hooks; inside a write or
// Tx it joins the transaction when the panel has WithTxAudit.
func Audit(ctx context.Context, action, resource string, meta map[string]any) error {
	ctx = adminContext(ctx)
	p := panelFrom(ctx)
	if p == nil {
		return errors.New("admin: Audit needs a panel request context")
	}
	ev := audit.Event{Action: action, Resource: resource, Outcome: audit.Success, Metadata: meta}
	if tx := CurrentTx(ctx); tx != nil && p.txRec != nil {
		return record(ctx, p.txRec(tx), ev)
	}
	rec := p.postRecorder(ctx)
	if rec == nil {
		return audit.ErrNoRecorder
	}
	return record(ctx, rec, ev)
}

var auditTable = nock.T("fletch_audit_log")

// SQLAudit returns a recorder that writes to the fletch_audit_log table of
// audit/postgres through tx, which must be a nock executor such as the
// *nock.Transaction of a panel write. Pass it to WithTxAudit.
func SQLAudit(tx any) audit.Recorder { return sqlAudit{tx} }

type sqlAudit struct{ tx any }

func (s sqlAudit) Record(ctx context.Context, e audit.Event) error {
	ex, ok := s.tx.(nock.Executor)
	if !ok {
		return errors.New("admin: SQLAudit needs a nock executor transaction")
	}
	e = e.WithDefaults()
	if err := e.Validate(); err != nil {
		return err
	}
	meta := e.Metadata
	if meta == nil {
		meta = map[string]any{}
	}
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	_, err = nock.Exec(ctx, ex, nock.Insert(auditTable).Values(
		nock.NewCol[time.Time]("", "occurred_at").Set(e.Time.UTC()),
		nock.NewCol[string]("", "actor").Set(e.Actor),
		nock.NewCol[string]("", "action").Set(e.Action),
		nock.NewCol[string]("", "resource").Set(e.Resource),
		nock.NewCol[string]("", "outcome").Set(string(e.Outcome)),
		nock.NewCol[string]("", "request_id").Set(e.RequestID),
		nock.NewCol[string]("", "ip").Set(e.IP),
		nock.NewCol[string]("", "metadata").Set(string(b)),
	))
	return err
}
