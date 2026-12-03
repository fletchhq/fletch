package quiver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"time"
)

// ErrJobNotFound is returned when no job with the given ID is in the state
// the operation needs.
var ErrJobNotFound = errors.New("quiver: job not found")

// Driver is the storage a Queue runs on. The engine decides every time and
// passes it in, so drivers keep no clock of their own. Calls that take a
// claimed job are no-ops when job.Lease is not the job's current lease.
type Driver interface {
	// Enqueue stores job, whose fields the engine has filled, as pending.
	Enqueue(ctx context.Context, job *RawJob) error
	// EnqueueBatch stores jobs, in one round trip where it can. None of
	// them has a UniqueKey.
	EnqueueBatch(ctx context.Context, jobs []*RawJob) error
	// Claim returns the due job that runs first, or nil. Due means pending
	// with ScheduledAt at or before Now, or running with its lease ended.
	// The claim sets State running, increments Attempt, sets StartedAt to
	// Now, mints a new Lease, and hides the job until LeaseUntil.
	Claim(ctx context.Context, req ClaimRequest) (*RawJob, error)
	// Ack completes the delivery and, when job.UniqueFor is set, holds its
	// UniqueKey until now plus UniqueFor.
	Ack(ctx context.Context, job *RawJob, now time.Time) error
	// Retry makes the delivery pending again at at, recording reason.
	Retry(ctx context.Context, job *RawJob, at time.Time, reason string) error
	// Snooze makes the delivery pending again at at and gives back its
	// attempt.
	Snooze(ctx context.Context, job *RawJob, at time.Time) error
	// Bury fails the job for good.
	Bury(ctx context.Context, job *RawJob, now time.Time, reason string) error
	// ExtendLease keeps a running delivery hidden until until.
	ExtendLease(ctx context.Context, job *RawJob, until time.Time) error
}

// ClaimRequest selects the job Claim takes. Due jobs run by priority, then
// ScheduledAt, then enqueue order. Jobs in paused queues are not claimed.
type ClaimRequest struct {
	// Queues limits the claim to these queues; empty means every queue.
	Queues []string
	// Kinds limits the claim to kinds with a handler. A driver that cannot
	// filter by kind may return other kinds; the engine snoozes them.
	Kinds      []string
	Now        time.Time
	LeaseUntil time.Time
}

// TxDriver is implemented by drivers that can store a job inside the
// caller's database transaction. It honours job.UniqueKey like
// UniqueDriver, and returns ErrNoTx for a tx type it does not take.
type TxDriver interface {
	EnqueueTx(ctx context.Context, tx any, job *RawJob) error
}

// UniqueDriver is implemented by drivers that enforce RawJob.UniqueKey.
type UniqueDriver interface {
	// EnqueueUnique stores job unless a job with the same UniqueKey is
	// pending or running, or completed with a UniqueUntil after
	// job.EnqueuedAt. Then it sets job.ID to that job's ID and reports
	// true.
	EnqueueUnique(ctx context.Context, job *RawJob) (duplicate bool, err error)
}

// DueSchedule is a schedule with its next run time.
type DueSchedule struct {
	Name string
	Next time.Time
}

// ScheduleDriver stores the next run of each schedule, shared by every
// worker, so each occurrence runs once.
type ScheduleDriver interface {
	// RegisterSchedule records a schedule, keeping an existing next time
	// unless the spec changed.
	RegisterSchedule(ctx context.Context, name, spec string, next time.Time) error
	// DueSchedules lists schedules whose next time is at or before now.
	DueSchedules(ctx context.Context, now time.Time) ([]DueSchedule, error)
	// AdvanceSchedule moves a schedule from one next time to another and
	// reports whether this caller won; only the winner enqueues.
	AdvanceSchedule(ctx context.Context, name string, from, to time.Time) (bool, error)
	// ListSchedules returns every stored schedule.
	ListSchedules(ctx context.Context) ([]DueSchedule, error)
}

// JobFilter selects stored jobs. Zero fields match everything; Limit <= 0
// means no limit. Results are newest first.
type JobFilter struct {
	State JobState
	Kind  string
	Queue string
	Limit int
}

// QueueStats counts one queue's jobs by state.
type QueueStats struct {
	Name   string           `json:"name"`
	Paused bool             `json:"paused"`
	Counts map[JobState]int `json:"counts"`
}

// AdminDriver is implemented by drivers whose stored jobs can be listed and
// changed, for operations tools and the dev dashboard.
type AdminDriver interface {
	ListJobs(ctx context.Context, f JobFilter) ([]*RawJob, error)
	// GetJob returns the job id, or ErrJobNotFound.
	GetJob(ctx context.Context, id string) (*RawJob, error)
	// RetryJob makes a failed or cancelled job pending at at with no
	// attempts used, or returns ErrJobNotFound.
	RetryJob(ctx context.Context, id string, at time.Time) error
	// CancelJob cancels a pending or running job, or returns
	// ErrJobNotFound. A running handler is not interrupted; its outcome is
	// ignored.
	CancelJob(ctx context.Context, id string, now time.Time) error
	// DeleteJob removes the job id in any state, or returns ErrJobNotFound.
	DeleteJob(ctx context.Context, id string) error
	// Purge deletes the jobs that match f, except running ones (Limit is
	// ignored), and returns how many.
	Purge(ctx context.Context, f JobFilter) (int, error)
	// Prune deletes finished jobs that finished before before.
	Prune(ctx context.Context, before time.Time) (int, error)
	PauseQueue(ctx context.Context, name string) error
	ResumeQueue(ctx context.Context, name string) error
	// QueueStats returns every queue that has jobs or is paused, by name.
	QueueStats(ctx context.Context) ([]QueueStats, error)
}

// Waker is implemented by drivers that hear about new jobs, such as through
// Postgres LISTEN/NOTIFY. Wake calls fn with the job's queue until ctx is
// done; Run then claims at once instead of waiting for the poll interval.
type Waker interface {
	Wake(ctx context.Context, fn func(queue string)) error
}

// Describer is implemented by drivers that describe themselves for
// Queue.Describe. A non-nil Capabilities narrows the optional interfaces
// the driver implements to those it can honour as configured, such as
// "unique" only on an SQS FIFO queue.
type Describer interface {
	Describe() Description
}

// NewID returns a random job id.
func NewID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
