package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"time"

	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/pubsub"
)

// ErrNoEvents is a Watch or Follow on an agent that neither publishes nor
// logs its run events.
var ErrNoEvents = errors.New("agent: no event broker or event log")

// Topic is the PubSub topic that carries a turn's events: "ai.turn.<id>".
func Topic(turn TurnID) pubsub.Topic[TurnEvent] {
	return pubsub.NewTopic[TurnEvent]("ai.turn." + string(turn))
}

// publish fans e out when the agent has a broker. Publishing is best
// effort: the event log, not PubSub, is the record a reload replays.
func (a *Agent) publish(ctx context.Context, e TurnEvent) {
	if a.broker != nil {
		_ = pubsub.Publish(ctx, a.broker, Topic(e.Turn), e)
	}
}

// Watch calls fn with each event published on the turn's topic from now
// on, until cancel is called or ctx is done. It needs WithEvents.
func (a *Agent) Watch(ctx context.Context, turn TurnID, fn func(TurnEvent)) (cancel func(), err error) {
	if a.broker == nil {
		return nil, ErrNoEvents
	}
	return pubsub.Subscribe(ctx, a.broker, Topic(turn), func(_ context.Context, m *pubsub.Message[TurnEvent]) error {
		fn(m.Data)
		return nil
	})
}

// followPoll is how often Follow reads the event log when the agent has no
// broker to wake it.
const followPoll = 100 * time.Millisecond

// Follow yields the turn's events with Seq above after: first those in the
// event log, then new ones as they are published (or, without a broker, as
// they are logged). It ends with a status event (nil Event) once the turn
// finishes or waits for a decision, or when ctx is done. A turn whose
// approvals are all decided is followed until it runs again and stops.
func (a *Agent) Follow(ctx context.Context, turn TurnID, after int64) iter.Seq2[TurnEvent, error] {
	return func(yield func(TurnEvent, error) bool) {
		if a.store == nil {
			yield(TurnEvent{}, ErrNoStore)
			return
		}
		if a.log == nil && a.broker == nil {
			yield(TurnEvent{}, ErrNoEvents)
			return
		}
		ctx, stop := context.WithCancel(ctx)
		defer stop()
		var live chan TurnEvent
		if a.broker != nil {
			live = make(chan TurnEvent, 256)
			cancel, err := a.Watch(ctx, turn, func(e TurnEvent) {
				select {
				case live <- e:
				case <-ctx.Done():
				}
			})
			if err != nil {
				yield(TurnEvent{}, err)
				return
			}
			defer cancel()
		}
		last := after
		replay := func() bool {
			if a.log == nil {
				return true
			}
			for e, err := range a.log.Events(ctx, turn, last) {
				if err != nil {
					yield(TurnEvent{}, err)
					return false
				}
				if !yield(e, nil) {
					return false
				}
				last = e.Seq
			}
			return true
		}
		finish := func(t *Turn) {
			if replay() {
				yield(TurnEvent{Turn: turn, Seq: last, Status: t.Status, Error: t.Error}, nil)
			}
		}
		if !replay() {
			return
		}
		t, err := a.store.Turn(ctx, turn)
		if err != nil {
			yield(TurnEvent{}, err)
			return
		}
		if waiting(t) {
			finish(t)
			return
		}
		var tick <-chan time.Time
		if live == nil {
			tk := time.NewTicker(followPoll)
			defer tk.Stop()
			tick = tk.C
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick:
				if !replay() {
					return
				}
				if t, err = a.store.Turn(ctx, turn); err != nil {
					yield(TurnEvent{}, err)
					return
				}
				if waiting(t) {
					finish(t)
					return
				}
			case e := <-live:
				if e.Event == nil {
					if paused(e.Status) {
						if replay() {
							yield(TurnEvent{Turn: turn, Seq: last, Status: e.Status, Error: e.Error}, nil)
						}
						return
					}
					continue
				}
				if e.Seq > last+1 && !replay() {
					return
				}
				if e.Seq <= last {
					continue
				}
				if !yield(e, nil) {
					return
				}
				last = e.Seq
			}
		}
	}
}

// paused reports whether a run that published status s has ended.
func paused(s Status) bool { return s.Final() || s == StatusAwaitingApproval }

// waiting reports whether t runs no more without a decision or a new
// message. A turn whose approvals are all decided is about to resume.
func waiting(t *Turn) bool {
	if t.Status.Final() {
		return true
	}
	if t.Status != StatusAwaitingApproval {
		return false
	}
	for _, ap := range t.Approvals {
		if ap.Status == ApprovalPending {
			return true
		}
	}
	return false
}

// Resolve records decision d on the approval and audits it as
// approval.resolved with the context's recorder. Of concurrent decisions
// on one approval exactly one wins; the others get ErrAlreadyResolved.
// Resolving does not resume the turn: call Resume or EnqueueResume once
// the turn's approvals are all decided (see Ready).
func Resolve(ctx context.Context, store ThreadStore, approvalID string, d Decision) (*Approval, error) {
	if store == nil {
		return nil, ErrNoStore
	}
	if len(d.Args) > 0 && !json.Valid(d.Args) {
		return nil, errors.New("agent: edited arguments are not valid JSON")
	}
	ap, err := store.ResolveApproval(ctx, approvalID, d)
	if err != nil {
		return nil, err
	}
	decision := "rejected"
	if ap.Status == ApprovalApproved {
		decision = "approved"
	}
	err = audit.Record(ctx, audit.Event{Actor: d.Actor, Action: "approval.resolved", Resource: "ai_approval/" + ap.ID, Metadata: map[string]any{
		"turn": string(ap.Turn), "thread": ap.ThreadID, "tool": ap.Tool, "call": ap.CallID, "decision": decision, "edited": len(ap.EditedArgs) > 0,
	}})
	if err != nil && !errors.Is(err, audit.ErrNoRecorder) {
		return ap, fmt.Errorf("agent: approval %s resolved, but not audited: %w", ap.ID, err)
	}
	return ap, nil
}

// Resolve is Resolve on the agent's store, audited to its recorder.
func (a *Agent) Resolve(ctx context.Context, approvalID string, d Decision) (*Approval, error) {
	return Resolve(a.auditCtx(ctx), a.store, approvalID, d)
}

// Ready reports whether every approval of the turn is decided, so Resume
// can run it.
func Ready(ctx context.Context, store ThreadStore, turn TurnID) (bool, error) {
	if store == nil {
		return false, ErrNoStore
	}
	t, err := store.Turn(ctx, turn)
	if err != nil {
		return false, err
	}
	if t.Status != StatusAwaitingApproval {
		return false, nil
	}
	for _, ap := range t.Approvals {
		if ap.Status == ApprovalPending {
			return false, nil
		}
	}
	return true, nil
}
