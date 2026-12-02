package quiver

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"
)

// ErrNotManaged is returned by the job methods of a Manager whose backend
// cannot list or change stored jobs.
var ErrNotManaged = errors.New("quiver: the queue's backend cannot list or change stored jobs")

// ErrJobNotFound is returned when no job with the given ID is in the state
// the operation needs.
var ErrJobNotFound = errors.New("quiver: job not found")

// ErrUnknownSchedule is returned by RunScheduleNow for a name that Every did
// not register in this process.
var ErrUnknownSchedule = errors.New("quiver: unknown schedule")

// JobState is where a stored job is in its life.
type JobState string

// The job states. A job waiting for a retry is pending; a job that used up
// its attempts is failed (buried).
const (
	JobPending   JobState = "pending"
	JobRunning   JobState = "running"
	JobFailed    JobState = "failed"
	JobCompleted JobState = "completed"
)

// JobInfo is one stored job, for development tools.
type JobInfo struct {
	ID          string          `json:"id"`
	Kind        string          `json:"kind"`
	State       JobState        `json:"state"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Attempt     int             `json:"attempt"`
	MaxAttempts int             `json:"max_attempts"`
	Error       string          `json:"error,omitempty"`
	// Schedule names the Every schedule that enqueued the job, if any.
	Schedule   string    `json:"schedule,omitempty"`
	EnqueuedAt time.Time `json:"enqueued_at,omitzero"`
	RunAt      time.Time `json:"run_at,omitzero"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// JobQuery selects stored jobs. Zero fields match everything; Limit <= 0
// means no limit.
type JobQuery struct {
	State JobState
	Kind  string
	Limit int
}

// ScheduleState is one periodic job with the time it runs next.
type ScheduleState struct {
	Name string    `json:"name"`
	Spec string    `json:"spec"`
	Next time.Time `json:"next,omitzero"`
}

// Manager is implemented by queues that development tools can manage. The
// queues NewQueue builds implement it; the job methods return ErrNotManaged
// unless the backend implements AdminBackend.
type Manager interface {
	// Jobs lists stored jobs, newest first.
	Jobs(ctx context.Context, q JobQuery) ([]JobInfo, error)
	// JobCounts counts stored jobs by state.
	JobCounts(ctx context.Context) (map[JobState]int, error)
	// Retry makes a failed job pending again with fresh attempts.
	Retry(ctx context.Context, id string) error
	// Delete removes a job in any state.
	Delete(ctx context.Context, id string) error
	// Purge deletes the jobs of kind ("" for every kind) in state ("" for
	// every state but running) and returns how many it deleted.
	Purge(ctx context.Context, kind string, state JobState) (int, error)
	// ScheduleStates lists the periodic jobs of this process with their
	// next run, sorted by name.
	ScheduleStates(ctx context.Context) ([]ScheduleState, error)
	// RunScheduleNow enqueues one run of a periodic job now, without moving
	// its next scheduled run.
	RunScheduleNow(ctx context.Context, name string) error
}

// AdminBackend is implemented by backends whose stored jobs can be listed
// and changed. now is the queue's clock.
type AdminBackend interface {
	ListJobs(ctx context.Context, q JobQuery, now time.Time) ([]JobInfo, error)
	CountJobs(ctx context.Context, now time.Time) (map[JobState]int, error)
	// RequeueJob makes the failed job id visible at at with no attempts
	// used, or returns ErrJobNotFound.
	RequeueJob(ctx context.Context, id string, at time.Time) error
	// DeleteJob removes the job id, or returns ErrJobNotFound.
	DeleteJob(ctx context.Context, id string) error
	PurgeJobs(ctx context.Context, kind string, state JobState, now time.Time) (int, error)
}

// ScheduleLister is implemented by backends that can report the next run of
// each registered schedule.
type ScheduleLister interface {
	ListSchedules(ctx context.Context) ([]DueSchedule, error)
}

// FailureRecorder is implemented by backends that keep the error of a
// failed attempt that will be retried. The engine calls it before Retry.
type FailureRecorder interface {
	RecordFailure(ctx context.Context, j Job, reason string) error
}

// ScheduleOf returns the name of the Every schedule that a job of kind runs,
// and whether kind is such a job.
func ScheduleOf(kind string) (string, bool) { return strings.CutPrefix(kind, periodicPrefix) }

func (e *engine) admin() (AdminBackend, error) {
	ab, ok := e.b.(AdminBackend)
	if !ok {
		return nil, ErrNotManaged
	}
	return ab, nil
}

func (e *engine) Jobs(ctx context.Context, q JobQuery) ([]JobInfo, error) {
	ab, err := e.admin()
	if err != nil {
		return nil, err
	}
	jobs, err := ab.ListJobs(ctx, q, e.cfg.Clock())
	for i := range jobs {
		jobs[i].Schedule, _ = ScheduleOf(jobs[i].Kind)
	}
	return jobs, err
}

func (e *engine) JobCounts(ctx context.Context) (map[JobState]int, error) {
	ab, err := e.admin()
	if err != nil {
		return nil, err
	}
	return ab.CountJobs(ctx, e.cfg.Clock())
}

func (e *engine) Retry(ctx context.Context, id string) error {
	ab, err := e.admin()
	if err != nil {
		return err
	}
	return ab.RequeueJob(ctx, id, e.cfg.Clock())
}

func (e *engine) Delete(ctx context.Context, id string) error {
	ab, err := e.admin()
	if err != nil {
		return err
	}
	return ab.DeleteJob(ctx, id)
}

func (e *engine) Purge(ctx context.Context, kind string, state JobState) (int, error) {
	ab, err := e.admin()
	if err != nil {
		return 0, err
	}
	if state == JobRunning {
		return 0, errors.New("quiver: running jobs cannot be purged")
	}
	return ab.PurgeJobs(ctx, kind, state, e.cfg.Clock())
}

func (e *engine) ScheduleStates(ctx context.Context) ([]ScheduleState, error) {
	e.mu.RLock()
	periodic := maps.Clone(e.periodic)
	anchors := maps.Clone(e.anchors)
	e.mu.RUnlock()
	stored := map[string]time.Time{}
	if sl, ok := e.b.(ScheduleLister); ok {
		list, err := sl.ListSchedules(ctx)
		if err != nil {
			return nil, err
		}
		for _, s := range list {
			stored[s.Name] = s.Next
		}
	}
	out := make([]ScheduleState, 0, len(periodic))
	for _, name := range slices.Sorted(maps.Keys(periodic)) {
		s := periodic[name]
		next, ok := stored[name]
		if !ok {
			next = nextOrFar(s, anchors[name])
		}
		out = append(out, ScheduleState{Name: name, Spec: s.String(), Next: next})
	}
	return out, nil
}

func (e *engine) RunScheduleNow(ctx context.Context, name string) error {
	e.mu.RLock()
	_, ok := e.periodic[name]
	e.mu.RUnlock()
	if !ok {
		return ErrUnknownSchedule
	}
	return e.b.Enqueue(ctx, Job{ID: NewID(), Kind: periodicPrefix + name, MaxAttempts: 1}, e.cfg.Clock())
}

// rawJSON is payload as JSON: as it is when it is valid JSON, else as a
// string.
func rawJSON(payload []byte) json.RawMessage {
	if len(payload) == 0 {
		return nil
	}
	if json.Valid(payload) {
		return append(json.RawMessage(nil), payload...)
	}
	b, _ := json.Marshal(string(payload))
	return b
}
