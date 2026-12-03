// Package quiver is Fletch's background job contract: typed jobs, retries
// with backoff, scheduled and periodic work, and a queue engine that storage
// backends plug into. It depends on nothing outside the standard library; the
// SQLite backend lives in quiver/goqite.
package quiver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// ErrNoPeriodic is returned by Every when the queue cannot run periodic jobs.
var ErrNoPeriodic = errors.New("quiver: queue does not support periodic jobs")

// ErrNoKindBackoff is returned by Backoff when the queue cannot set a retry
// backoff per job kind.
var ErrNoKindBackoff = errors.New("quiver: queue does not support per-kind backoff")

// Description is what a Queue reports about itself for `fletch ax inspect`.
// Settings are already redacted.
type Description struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
}

// JobArgs is the typed payload of a job. Kind names the job type and must be
// the same on every value of the type, so implement it on a struct value.
type JobArgs interface {
	Kind() string
}

// Job is one unit of work as a handler sees it.
type Job struct {
	ID          string
	Kind        string
	Payload     []byte
	Attempt     int // 1 on the first delivery
	MaxAttempts int
	// Trace is the trace context an Observer recorded when the job was
	// enqueued. Backends that store it keep the job's run in the
	// enqueuer's trace; the memory backend does.
	Trace string
	// UniqueKey is the key given to UniqueKey, or "".
	UniqueKey string
}

// HandlerFunc processes a job. Returning an error, or panicking, fails the
// attempt; the job is retried with backoff until MaxAttempts is reached.
type HandlerFunc func(ctx context.Context, job Job) error

// EnqueueOptions is the resolved form of the EnqueueOption values.
type EnqueueOptions struct {
	// RunAt is the earliest delivery time. Zero means now plus Delay.
	RunAt time.Time
	// Delay postpones delivery relative to the queue's clock.
	Delay time.Duration
	// MaxAttempts overrides the queue default when positive.
	MaxAttempts int
	// UniqueKey, when set, skips the enqueue while a job with the same key
	// is pending or running. See UniqueKey.
	UniqueKey string
}

// EnqueueOption customizes one Enqueue call.
type EnqueueOption func(*EnqueueOptions)

// At delivers the job no earlier than t.
func At(t time.Time) EnqueueOption { return func(o *EnqueueOptions) { o.RunAt = t } }

// In delivers the job no earlier than d from now, by the queue's clock.
func In(d time.Duration) EnqueueOption { return func(o *EnqueueOptions) { o.Delay = d } }

// MaxAttempts sets how many times the job is delivered before it is buried.
func MaxAttempts(n int) EnqueueOption { return func(o *EnqueueOptions) { o.MaxAttempts = n } }

// Queue is a job queue with at-least-once delivery. Implementations must not
// do I/O in their constructors.
type Queue interface {
	// EnqueueRaw adds a job of the given kind.
	EnqueueRaw(ctx context.Context, kind string, payload []byte, opts EnqueueOptions) error
	// HandleRaw registers the handler for a kind. Jobs of kinds without a
	// handler stay queued.
	HandleRaw(kind string, h HandlerFunc)
	// Run delivers jobs until ctx is done, then waits for in-flight handlers
	// to finish. Handlers are not canceled by ctx.
	Run(ctx context.Context) error
	// RunDue delivers every job that is due now, on the calling goroutine,
	// and returns how many it handled. It makes tests deterministic.
	RunDue(ctx context.Context) (int, error)
	// Describe reports the provider for AX inspection.
	Describe() Description
}

// Handle registers a typed handler. The JSON payload is decoded into T.
func Handle[T JobArgs](q Queue, fn func(ctx context.Context, args T) error) {
	var zero T
	q.HandleRaw(zero.Kind(), func(ctx context.Context, j Job) error {
		var args T
		if err := json.Unmarshal(j.Payload, &args); err != nil {
			return fmt.Errorf("quiver: decode %s job %s: %w", j.Kind, j.ID, err)
		}
		return fn(ctx, args)
	})
}

// Enqueue adds a typed job.
func Enqueue[T JobArgs](ctx context.Context, q Queue, args T, opts ...EnqueueOption) error {
	payload, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("quiver: encode %s: %w", args.Kind(), err)
	}
	var o EnqueueOptions
	for _, opt := range opts {
		opt(&o)
	}
	return q.EnqueueRaw(ctx, args.Kind(), payload, o)
}

// Inspector is implemented by queues that can list what this process has
// registered on them, for development tools. The queues NewQueue builds
// implement it.
type Inspector interface {
	// Kinds returns the job kinds with a handler, sorted, without the
	// internal kinds of periodic jobs.
	Kinds() []string
	// Schedules returns the periodic jobs registered with Every, sorted by
	// name.
	Schedules() []ScheduleInfo
}

// ScheduleInfo is one periodic job.
type ScheduleInfo struct {
	Name string `json:"name"`
	// Spec is the schedule's String form, such as "interval:1m0s" or a
	// cron expression.
	Spec string `json:"spec"`
}

// KindBackoff is implemented by queues that can retry one job kind on its
// own curve. The queues NewQueue builds implement it.
type KindBackoff interface {
	// BackoffRaw sets the delay before retrying a job of kind after its nth
	// failed attempt, in place of the queue's WithBackoff. A nil fn restores
	// the queue's.
	BackoffRaw(kind string, fn func(attempt int) time.Duration)
}

// Backoff sets the retry delays of jobs of type T, so one kind can retry
// after 2, 10, and 30 minutes while the rest of the queue keeps its
// default. Like Handle it is set per process, on every worker. To not retry
// at all, enqueue with MaxAttempts(1).
func Backoff[T JobArgs](q Queue, fn func(attempt int) time.Duration) error {
	kb, ok := q.(KindBackoff)
	if !ok {
		return ErrNoKindBackoff
	}
	var zero T
	kb.BackoffRaw(zero.Kind(), fn)
	return nil
}
