package agent

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/quiver"
)

// RunJobTimeout bounds one attempt of a RunJob unless the enqueue sets
// quiver.Timeout.
const RunJobTimeout = 5 * time.Minute

// RunJob runs, or resumes, one turn in the background. Register installs
// its handler.
type RunJob struct {
	Agent    string `json:"agent"`
	ThreadID string `json:"thread_id"`
	Turn     TurnID `json:"turn"`
}

// Kind implements quiver.JobArgs.
func (RunJob) Kind() string { return "ai.agent.turn" }

// Defaults makes the job unique per turn, so a turn never runs twice at
// once, and gives it RunJobTimeout.
func (j RunJob) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{UniqueKey: "turn:" + string(j.Turn), Timeout: RunJobTimeout}
}

// Register handles RunJob on q for agents, matched by name. A turn that
// waits for approval ends the job; EnqueueResume continues it. A rate
// limit with a Retry-After snoozes the job; a guardrail trip or an invalid
// request discards it; another failure is retried, and fails the turn on
// the last attempt.
func Register(q quiver.Queue, agents ...*Agent) error {
	byName := make(map[string]*Agent, len(agents))
	for _, a := range agents {
		if a == nil {
			return errors.New("agent: Register: nil agent")
		}
		if _, dup := byName[a.name]; dup {
			return fmt.Errorf("agent: Register: two agents are named %q", a.name)
		}
		if a.store == nil {
			return fmt.Errorf("agent: Register: agent %s has no ThreadStore", a.name)
		}
		byName[a.name] = a
	}
	quiver.Handle(q, func(ctx context.Context, job *quiver.Job[RunJob]) error {
		a, ok := byName[job.Args.Agent]
		if !ok {
			return quiver.Discard(fmt.Errorf("agent: no agent named %q is registered", job.Args.Agent))
		}
		_, err := a.resumeTurn(ctx, job.Args.Turn, true, func(ai.Event, error) bool { return true })
		out := jobError(err)
		if out != nil && !quiver.IsSnooze(out) && job.MaxAttempts > 0 && job.Attempt >= job.MaxAttempts {
			a.failQueued(ctx, job.Args.Turn, err)
		}
		return out
	})
	return nil
}

// ResumeJob is Resume as RunJob runs it, for job handlers of their own
// such as Converse's: it takes over a turn a crashed worker left running,
// and a transient failure leaves the turn queued for the job's next
// attempt. JobError maps its error to the job's outcome.
func (a *Agent) ResumeJob(ctx context.Context, turn TurnID) (*Result, error) {
	return a.resumeTurn(ctx, turn, true, func(ai.Event, error) bool { return true })
}

// JobError maps the error of a background turn to what Quiver does with
// its job, as RunJob does: nil once the turn waits for approval, is
// finished, or runs elsewhere; quiver.Snooze for a rate limit with a
// Retry-After; quiver.Discard for a guardrail trip or an invalid request;
// err itself, retried, otherwise.
func JobError(err error) error { return jobError(err) }

// failQueued fails a turn whose last attempt left it queued.
func (a *Agent) failQueued(ctx context.Context, id TurnID, cause error) {
	t, err := a.store.Turn(ctx, id)
	if err != nil || t.Status != StatusQueued {
		return
	}
	t.Status, t.Error = StatusFailed, cause.Error()
	if a.store.SaveTurn(ctx, t) == nil {
		a.publish(ctx, TurnEvent{Turn: id, Seq: t.Seq, Status: t.Status, Error: t.Error})
	}
}

// jobError maps a turn's error to what Quiver does with the job.
func jobError(err error) error {
	var pe *ai.ProviderError
	var ge *ai.GuardrailError
	switch {
	case err == nil, errors.Is(err, ErrPendingApprovals), errors.Is(err, ErrNotResumable), errors.Is(err, ErrConflict), errors.Is(err, ai.ErrStopped):
		return nil
	case errors.Is(err, ai.ErrRateLimited) && errors.As(err, &pe) && pe.RetryAfter > 0:
		return quiver.Snooze(pe.RetryAfter)
	case errors.As(err, &ge), errors.Is(err, ai.ErrInvalidRequest):
		return quiver.Discard(err)
	}
	return err
}

// Enqueue stores in as a new turn of the thread and enqueues a RunJob for
// it. opts override the job's defaults.
func (a *Agent) Enqueue(ctx context.Context, q quiver.Queue, threadID string, in ai.Message, opts ...quiver.EnqueueOption) (TurnID, error) {
	id, err := a.Begin(ctx, threadID, in)
	if err != nil {
		return "", err
	}
	t, err := a.store.Turn(ctx, id)
	if err != nil {
		return "", err
	}
	if _, err := quiver.Enqueue(ctx, q, RunJob{Agent: a.name, ThreadID: t.ThreadID, Turn: id}, opts...); err != nil {
		return "", err
	}
	return id, nil
}

// EnqueueTx is Enqueue with the job enqueued inside tx, so it runs only if
// tx commits. The turn itself is stored outside tx: when tx rolls back it
// stays queued and is never run.
func (a *Agent) EnqueueTx(ctx context.Context, q quiver.Queue, tx any, threadID string, in ai.Message, opts ...quiver.EnqueueOption) (TurnID, error) {
	id, err := a.Begin(ctx, threadID, in)
	if err != nil {
		return "", err
	}
	t, err := a.store.Turn(ctx, id)
	if err != nil {
		return "", err
	}
	if _, err := quiver.EnqueueTx(ctx, q, tx, RunJob{Agent: a.name, ThreadID: t.ThreadID, Turn: id}, opts...); err != nil {
		return "", err
	}
	return id, nil
}

// EnqueueResume enqueues a RunJob that resumes the turn, typically once
// its approvals are decided.
func (a *Agent) EnqueueResume(ctx context.Context, q quiver.Queue, turn TurnID, opts ...quiver.EnqueueOption) error {
	if a.store == nil {
		return ErrNoStore
	}
	t, err := a.store.Turn(ctx, turn)
	if err != nil {
		return err
	}
	_, err = quiver.Enqueue(ctx, q, RunJob{Agent: a.name, ThreadID: t.ThreadID, Turn: turn}, opts...)
	return err
}
