package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"
)

var (
	// ErrAlreadyImpersonating refuses an impersonation started from an
	// impersonation session.
	ErrAlreadyImpersonating = errors.New("auth: already impersonating")
	// ErrSelfImpersonation refuses an impersonation of the actor's own user.
	ErrSelfImpersonation = errors.New("auth: cannot impersonate yourself")
	// ErrNotImpersonating is Impersonation.Stop on a session that is not an
	// impersonation.
	ErrNotImpersonating = errors.New("auth: not impersonating")
)

// The actions of an ImpersonationEvent.
const (
	ImpersonationStart  = "impersonation.start"
	ImpersonationStop   = "impersonation.stop"
	ImpersonationDenied = "impersonation.denied"
)

// ImpersonationEvent is one audited impersonation step. Actor is always the
// real user, never the impersonated one. admin.ImpersonationAudit records it
// as an audit.Event.
type ImpersonationEvent struct {
	Action string
	Actor  string
	Target string
	IP     string
	Reason string
	// Err is why a start was denied.
	Err  error
	Time time.Time
}

// Impersonation lets an authorized user act as another through a
// SessionCookie. Starting parks the actor's session server-side, under a
// new id, and issues an impersonation session (Subject the target,
// ImpersonatorID the actor) under another new id; stopping restores the
// actor's session under a third. Ending the parked session, by RevokeUser
// or RevokeOthers on the actor, ends the impersonation on its next request.
type Impersonation struct {
	c         *SessionCookie
	authorize func(ctx context.Context, actor, target string) error
	record    func(ctx context.Context, e ImpersonationEvent) error
}

// NewImpersonation returns an Impersonation over c. authorize decides
// whether actor may impersonate target, returning an error to refuse; record
// writes each start, stop, and denial, and a start whose record fails is
// undone. Both are required.
func NewImpersonation(c *SessionCookie, authorize func(ctx context.Context, actor, target string) error, record func(ctx context.Context, e ImpersonationEvent) error) (*Impersonation, error) {
	switch {
	case c == nil:
		return nil, errors.New("auth: NewImpersonation needs a SessionCookie")
	case authorize == nil:
		return nil, errors.New("auth: NewImpersonation needs an authorize func")
	case record == nil:
		return nil, errors.New("auth: NewImpersonation needs a record func")
	}
	return &Impersonation{c: c, authorize: authorize, record: record}, nil
}

// Start makes the request's user act as target and sets the new session's
// cookie on w. reason is recorded with the event. It returns
// ErrUnauthenticated without a session, ErrAlreadyImpersonating from an
// impersonation session, ErrSelfImpersonation for the actor's own user, or
// authorize's error; each refusal is recorded as ImpersonationDenied.
func (im *Impersonation) Start(w http.ResponseWriter, r *http.Request, target, reason string) error {
	ctx := r.Context()
	sess, err := im.c.AuthenticateSession(r)
	if err != nil {
		return err
	}
	ev := ImpersonationEvent{Actor: sess.Subject, Target: target, IP: ClientIP(r), Reason: reason, Time: im.c.now()}
	switch {
	case sess.ImpersonatorID != "":
		ev.Actor = sess.ImpersonatorID
		return im.deny(ctx, ev, ErrAlreadyImpersonating)
	case target == "":
		return im.deny(ctx, ev, errors.New("auth: no impersonation target"))
	case target == sess.Subject:
		return im.deny(ctx, ev, ErrSelfImpersonation)
	}
	if err := im.authorize(ctx, sess.Subject, target); err != nil {
		return im.deny(ctx, ev, err)
	}

	parked := sess
	parked.ID, err = NewSessionID()
	if err != nil {
		return err
	}
	if err := im.c.store.Save(ctx, parked); err != nil {
		return err
	}
	imp, err := im.c.saveNew(r, Session{
		Subject: target, ImpersonatorID: sess.Subject, ImpersonatorSessionID: parked.ID,
		AuthTime: sess.AuthTime, AMR: slices.Clone(sess.AMR),
	}, sess.ExpiresAt)
	if err != nil {
		return errors.Join(err, im.c.store.Delete(ctx, parked.ID))
	}
	ev.Action = ImpersonationStart
	if err := im.record(ctx, ev); err != nil {
		return errors.Join(fmt.Errorf("auth: impersonation not started, audit failed: %w", err),
			im.c.store.Delete(ctx, imp.ID), im.c.store.Delete(ctx, parked.ID))
	}
	if err := im.c.store.Delete(ctx, sess.ID); err != nil {
		return err
	}
	im.c.revoked(sess.ID)
	im.c.setCookie(w, r, imp)
	return nil
}

func (im *Impersonation) deny(ctx context.Context, ev ImpersonationEvent, err error) error {
	ev.Action, ev.Err = ImpersonationDenied, err
	if rerr := im.record(ctx, ev); rerr != nil {
		return errors.Join(err, rerr)
	}
	return err
}

// Stop ends the request's impersonation: it restores the impersonator's
// session under a new id, deletes the impersonation session, and sets the
// cookie on w. It returns ErrNotImpersonating for any other session, and
// ErrUnauthenticated without one. The impersonation has ended even when
// the returned error is a failed record.
func (im *Impersonation) Stop(w http.ResponseWriter, r *http.Request) error {
	ctx := r.Context()
	sess, err := im.c.AuthenticateSession(r)
	if err != nil {
		return err
	}
	if sess.ImpersonatorID == "" {
		return ErrNotImpersonating
	}
	parked, err := im.c.impersonatorSession(ctx, sess)
	if errors.Is(err, ErrNotFound) {
		return ErrUnauthenticated
	}
	if err != nil {
		return err
	}
	restored := parked
	restored.ID, restored.IP = "", ""
	restored, err = im.c.saveNew(r, restored, parked.ExpiresAt)
	if err != nil {
		return err
	}
	for _, id := range []string{sess.ID, parked.ID} {
		if err := im.c.store.Delete(ctx, id); err != nil {
			return errors.Join(err, im.c.store.Delete(ctx, restored.ID))
		}
		im.c.revoked(id)
	}
	im.c.setCookie(w, r, restored)
	ev := ImpersonationEvent{Action: ImpersonationStop, Actor: sess.ImpersonatorID, Target: sess.Subject, IP: ClientIP(r), Time: im.c.now()}
	if err := im.record(ctx, ev); err != nil {
		return fmt.Errorf("auth: impersonation stopped, audit failed: %w", err)
	}
	return nil
}

// impersonatorSession loads the parked session behind impersonation session
// sess. A missing one, or one that is not the impersonator's own, is
// ErrNotFound.
func (c *SessionCookie) impersonatorSession(ctx context.Context, sess Session) (Session, error) {
	if sess.ImpersonatorSessionID == "" {
		return Session{}, ErrNotFound
	}
	parked, err := c.store.Load(ctx, sess.ImpersonatorSessionID)
	if err != nil {
		return Session{}, err
	}
	if parked.Subject != sess.ImpersonatorID || parked.ImpersonatorID != "" {
		return Session{}, ErrNotFound
	}
	return parked, nil
}
