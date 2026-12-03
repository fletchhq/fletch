// Package quiver is Fletch's background job system: typed jobs and workers,
// retries with backoff, discard and snooze, named queues with their own
// concurrency, priorities, unique and transactional enqueues, lease
// heartbeats, retention, middleware, and typed periodic schedules. Storage
// is a Driver; the core depends on nothing outside the standard library.
// Drivers: Memory (in process), quiver/sqlite (SQLite), quiver/postgres, and
// quiver/sqs.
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

// DefaultQueue is the queue of jobs enqueued without OnQueue.
const DefaultQueue = "default"

// Priorities run from 1, the most urgent, to 4. Jobs enqueued without
// Priority get DefaultPriority, so 1 stays free for urgent work.
const (
	MinPriority     = 1
	MaxPriority     = 4
	DefaultPriority = 2
)

// Description is what a Queue reports about itself for `fletch ax inspect`.
// Settings are already redacted. Capabilities lists the optional driver
// capabilities the queue has: "tx", "unique", "schedule", "admin".
type Description struct {
	Provider     string            `json:"provider"`
	Settings     map[string]string `json:"settings,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
}

// JobArgs is the typed payload of a job. Kind names the job type and must be
// the same on every value of the type, so implement it on a struct value.
// The value is stored as JSON.
type JobArgs interface {
	Kind() string
}

// JobDefaults are the per-type settings of a job. Zero fields keep the
// queue's defaults. Options given to Enqueue override them.
type JobDefaults struct {
	Queue       string
	Priority    int
	MaxAttempts int
	// Timeout cancels the handler's context after this long.
	Timeout time.Duration
	// Backoff is the delay before retrying after the nth failed attempt.
	// It is read from the zero value when the worker is registered.
	Backoff func(attempt int) time.Duration
	// UniqueKey and UniqueFor work as Unique(UniqueKey, UniqueFor(d)). The
	// key may depend on the value, such as "invoice:" + id.
	UniqueKey string
	UniqueFor time.Duration
}

// JobArgsWithDefaults is implemented by JobArgs that carry JobDefaults.
type JobArgsWithDefaults interface {
	JobArgs
	Defaults() JobDefaults
}

// JobState is where a stored job is in its life.
type JobState string

// The job states. A job waiting for its run time or for a retry is pending.
// A job that used its attempts or was discarded is failed.
const (
	JobPending   JobState = "pending"
	JobRunning   JobState = "running"
	JobCompleted JobState = "completed"
	JobFailed    JobState = "failed"
	JobCancelled JobState = "cancelled"
)

// JobStates lists every state, in lifecycle order.
var JobStates = []JobState{JobPending, JobRunning, JobCompleted, JobFailed, JobCancelled}

// Finished reports whether s is a final state, kept only for retention.
func (s JobState) Finished() bool {
	return s == JobCompleted || s == JobFailed || s == JobCancelled
}

// ScheduleMetaKey is the Meta key that holds the name of the schedule that
// enqueued a job.
const ScheduleMetaKey = "quiver.schedule"

// RawJob is a stored job as drivers move it and tools inspect it.
type RawJob struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Queue    string          `json:"queue"`
	Priority int             `json:"priority"`
	Payload  json.RawMessage `json:"payload,omitempty"`
	State    JobState        `json:"state"`
	// Attempt is 1 on the first delivery. A snooze does not count.
	Attempt     int               `json:"attempt"`
	MaxAttempts int               `json:"max_attempts"`
	Tags        []string          `json:"tags,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`
	// Trace is the trace context an Observer recorded at enqueue.
	Trace     string `json:"trace,omitempty"`
	UniqueKey string `json:"unique_key,omitempty"`
	// UniqueFor is how long UniqueKey stays held after the job completes.
	UniqueFor time.Duration `json:"unique_for,omitempty"`
	// UniqueUntil is when a completed job releases UniqueKey: its
	// completion time plus UniqueFor.
	UniqueUntil time.Time `json:"unique_until,omitzero"`
	// Timeout bounds one run of the handler; zero uses the kind's.
	Timeout time.Duration `json:"timeout,omitempty"`
	// Error is the error of the latest failed attempt.
	Error       string    `json:"error,omitempty"`
	EnqueuedAt  time.Time `json:"enqueued_at,omitzero"`
	ScheduledAt time.Time `json:"scheduled_at,omitzero"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	CompletedAt time.Time `json:"completed_at,omitzero"`
	// Lease identifies the current delivery. Drivers set it on Claim and
	// ignore Ack, Retry, Snooze, Bury, and ExtendLease calls whose Lease
	// is not the job's current one, so a worker whose lease ran out cannot
	// act on the delivery that replaced it.
	Lease string `json:"-"`
}

// Schedule returns the name of the schedule that enqueued j, or "".
func (j *RawJob) Schedule() string { return j.Meta[ScheduleMetaKey] }

// Clone returns a deep copy of j.
func (j *RawJob) Clone() *RawJob {
	c := *j
	c.Payload = append(json.RawMessage(nil), j.Payload...)
	c.Tags = append([]string(nil), j.Tags...)
	if j.Meta != nil {
		c.Meta = make(map[string]string, len(j.Meta))
		for k, v := range j.Meta {
			c.Meta[k] = v
		}
	}
	return &c
}

// Job is a typed job as a handler sees it.
type Job[T JobArgs] struct {
	RawJob
	Args T
}

// HandlerFunc processes a raw job. A nil error completes it. Discard and
// Snooze errors bury or postpone it; any other error, or a panic, fails the
// attempt, which is retried with backoff until MaxAttempts is reached.
type HandlerFunc func(ctx context.Context, job *RawJob) error

// Worker is a struct worker for jobs of type T.
type Worker[T JobArgs] interface {
	Work(ctx context.Context, job *Job[T]) error
}

// Handle registers fn as the handler of T's kind. T's JobDefaults Backoff
// and Timeout, when T has them, apply to every job of the kind. A payload
// that does not decode into T is discarded.
func Handle[T JobArgs](q Queue, fn func(ctx context.Context, job *Job[T]) error) {
	var zero T
	kind := zero.Kind()
	if d, ok := any(zero).(JobArgsWithDefaults); ok {
		def := d.Defaults()
		if kb, ok := q.(KindBackoff); ok && def.Backoff != nil {
			kb.BackoffRaw(kind, def.Backoff)
		}
		if kt, ok := q.(KindTimeout); ok && def.Timeout > 0 {
			kt.TimeoutRaw(kind, def.Timeout)
		}
	}
	q.HandleRaw(kind, func(ctx context.Context, raw *RawJob) error {
		job := &Job[T]{RawJob: *raw}
		if err := json.Unmarshal(raw.Payload, &job.Args); err != nil {
			return Discard(fmt.Errorf("quiver: decode %s job %s: %w", raw.Kind, raw.ID, err))
		}
		return fn(ctx, job)
	})
}

// HandleWorker registers w as the handler of T's kind, as Handle does.
func HandleWorker[T JobArgs](q Queue, w Worker[T]) { Handle(q, w.Work) }

// Queue is a job queue with at-least-once delivery. New builds one on a
// Driver; Memory is one in process.
type Queue interface {
	// EnqueueRaw stores items and returns their IDs in order. A unique
	// item that matches a live job returns that job's ID.
	EnqueueRaw(ctx context.Context, items ...EnqueueItem) ([]string, error)
	// EnqueueRawTx stores items inside tx, so they exist only if tx
	// commits. It returns ErrNoTx when the queue cannot.
	EnqueueRawTx(ctx context.Context, tx any, items ...EnqueueItem) ([]string, error)
	// HandleRaw registers the handler for a kind. Jobs of kinds without a
	// handler stay queued.
	HandleRaw(kind string, h HandlerFunc)
	// Use adds middleware around every handler.
	Use(mw ...Middleware)
	// Run works the queue's lanes until ctx is done, then waits for
	// in-flight handlers to finish. Handlers are not canceled by ctx.
	Run(ctx context.Context) error
	// RunDue delivers every job that is due now, in every queue, on the
	// calling goroutine, and returns how many it handled. It makes tests
	// deterministic.
	RunDue(ctx context.Context) (int, error)
	// Describe reports the provider for AX inspection.
	Describe() Description
}

// Inspector is implemented by queues that can list what this process has
// registered on them, for development tools.
type Inspector interface {
	// Kinds returns the job kinds with a handler, sorted, without the
	// internal kinds of Every schedules.
	Kinds() []string
	// Schedules returns the registered schedules, sorted by name.
	Schedules() []ScheduleInfo
}

// ScheduleInfo is one registered schedule.
type ScheduleInfo struct {
	Name string `json:"name"`
	// Spec is the Spec's String form, such as "interval:1m0s".
	Spec string `json:"spec"`
	// Kind is the kind of job each occurrence enqueues.
	Kind string `json:"kind"`
}

// QueueSelector is implemented by queues whose Run can be limited to some
// named queues, such as a worker process that serves only the critical
// queue.
type QueueSelector interface {
	// WorkQueues limits Run to the named queues, each with its configured
	// lane concurrency, or the default concurrency when it has no lane.
	// With no names Run works every lane again. Call it before Run.
	WorkQueues(names ...string)
}

// KindBackoff is implemented by queues that can retry one job kind on its
// own curve.
type KindBackoff interface {
	// BackoffRaw sets the delay before retrying a job of kind after its nth
	// failed attempt. A nil fn restores the queue's.
	BackoffRaw(kind string, fn func(attempt int) time.Duration)
}

// KindTimeout is implemented by queues that can bound how long a handler of
// one job kind runs.
type KindTimeout interface {
	// TimeoutRaw cancels the context of a kind's handler after d. d <= 0
	// removes the timeout.
	TimeoutRaw(kind string, d time.Duration)
}

// ErrNoKindBackoff is returned by Backoff when the queue cannot set a retry
// backoff per job kind.
var ErrNoKindBackoff = errors.New("quiver: queue does not support per-kind backoff")

// Backoff sets the retry delays of jobs of type T in place of the queue's
// WithBackoff. Like Handle it is set per process, on every worker.
func Backoff[T JobArgs](q Queue, fn func(attempt int) time.Duration) error {
	kb, ok := q.(KindBackoff)
	if !ok {
		return ErrNoKindBackoff
	}
	var zero T
	kb.BackoffRaw(zero.Kind(), fn)
	return nil
}
