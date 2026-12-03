package quiver

import (
	"context"
	"errors"
	"maps"
	"slices"
	"time"
)

// ErrNotManaged is returned by the job methods of a Manager whose driver is
// not an AdminDriver.
var ErrNotManaged = errors.New("quiver: the queue's driver cannot list or change stored jobs")

// ScheduleState is one registered schedule with the time it runs next.
type ScheduleState struct {
	Name string    `json:"name"`
	Spec string    `json:"spec"`
	Kind string    `json:"kind"`
	Next time.Time `json:"next,omitzero"`
}

// Manager is implemented by queues that operations tools can manage. The
// queues New builds implement it; the job methods return ErrNotManaged
// unless the driver is an AdminDriver.
type Manager interface {
	// Jobs lists stored jobs, newest first.
	Jobs(ctx context.Context, f JobFilter) ([]*RawJob, error)
	// Job returns one stored job, or ErrJobNotFound.
	Job(ctx context.Context, id string) (*RawJob, error)
	// JobCounts counts stored jobs by state across queues.
	JobCounts(ctx context.Context) (map[JobState]int, error)
	// QueueStats counts each queue's jobs by state.
	QueueStats(ctx context.Context) ([]QueueStats, error)
	// Retry makes a failed or cancelled job pending now, with fresh
	// attempts.
	Retry(ctx context.Context, id string) error
	// Cancel stops a pending or running job from running (again).
	Cancel(ctx context.Context, id string) error
	// Delete removes a job in any state.
	Delete(ctx context.Context, id string) error
	// Purge deletes the jobs that match f, except running ones, and
	// returns how many.
	Purge(ctx context.Context, f JobFilter) (int, error)
	// PauseQueue stops every worker from claiming the queue's jobs until
	// ResumeQueue.
	PauseQueue(ctx context.Context, name string) error
	ResumeQueue(ctx context.Context, name string) error
	// ScheduleStates lists the schedules of this process with their next
	// run, sorted by name.
	ScheduleStates(ctx context.Context) ([]ScheduleState, error)
	// RunScheduleNow enqueues one occurrence of a schedule now, without
	// moving its next run.
	RunScheduleNow(ctx context.Context, name string) error
}

func (e *engine) admin() (AdminDriver, error) {
	ad, ok := e.d.(AdminDriver)
	if !ok || !e.caps["admin"] {
		return nil, ErrNotManaged
	}
	return ad, nil
}

func (e *engine) Jobs(ctx context.Context, f JobFilter) ([]*RawJob, error) {
	ad, err := e.admin()
	if err != nil {
		return nil, err
	}
	return ad.ListJobs(ctx, f)
}

func (e *engine) Job(ctx context.Context, id string) (*RawJob, error) {
	ad, err := e.admin()
	if err != nil {
		return nil, err
	}
	return ad.GetJob(ctx, id)
}

func (e *engine) QueueStats(ctx context.Context) ([]QueueStats, error) {
	ad, err := e.admin()
	if err != nil {
		return nil, err
	}
	return ad.QueueStats(ctx)
}

func (e *engine) JobCounts(ctx context.Context) (map[JobState]int, error) {
	stats, err := e.QueueStats(ctx)
	if err != nil {
		return nil, err
	}
	out := map[JobState]int{}
	for _, s := range JobStates {
		out[s] = 0
	}
	for _, q := range stats {
		for s, n := range q.Counts {
			out[s] += n
		}
	}
	return out, nil
}

func (e *engine) Retry(ctx context.Context, id string) error {
	ad, err := e.admin()
	if err != nil {
		return err
	}
	j, err := ad.GetJob(ctx, id)
	if err != nil {
		return err
	}
	if err := ad.RetryJob(ctx, id, e.cfg.Clock()); err != nil {
		return err
	}
	e.poke(j.Queue)
	return nil
}

func (e *engine) Cancel(ctx context.Context, id string) error {
	ad, err := e.admin()
	if err != nil {
		return err
	}
	return ad.CancelJob(ctx, id, e.cfg.Clock())
}

func (e *engine) Delete(ctx context.Context, id string) error {
	ad, err := e.admin()
	if err != nil {
		return err
	}
	return ad.DeleteJob(ctx, id)
}

func (e *engine) Purge(ctx context.Context, f JobFilter) (int, error) {
	ad, err := e.admin()
	if err != nil {
		return 0, err
	}
	if f.State == JobRunning {
		return 0, errors.New("quiver: running jobs cannot be purged")
	}
	return ad.Purge(ctx, f)
}

func (e *engine) PauseQueue(ctx context.Context, name string) error {
	ad, err := e.admin()
	if err != nil {
		return err
	}
	return ad.PauseQueue(ctx, name)
}

func (e *engine) ResumeQueue(ctx context.Context, name string) error {
	ad, err := e.admin()
	if err != nil {
		return err
	}
	if err := ad.ResumeQueue(ctx, name); err != nil {
		return err
	}
	e.poke(name)
	return nil
}

func (e *engine) ScheduleStates(ctx context.Context) ([]ScheduleState, error) {
	e.mu.RLock()
	local := maps.Clone(e.periodic)
	e.mu.RUnlock()
	stored := map[string]time.Time{}
	if e.sched != nil && len(local) > 0 {
		list, err := e.sched.ListSchedules(ctx)
		if err != nil {
			return nil, err
		}
		for _, s := range list {
			stored[s.Name] = s.Next
		}
	}
	out := make([]ScheduleState, 0, len(local))
	for _, name := range slices.Sorted(maps.Keys(local)) {
		p := local[name]
		next, ok := stored[name]
		if !ok {
			next = nextOrFar(p.spec, p.anchor)
		}
		out = append(out, ScheduleState{Name: name, Spec: p.spec.String(), Kind: p.kind, Next: next})
	}
	return out, nil
}

func (e *engine) RunScheduleNow(ctx context.Context, name string) error {
	e.mu.RLock()
	p, ok := e.periodic[name]
	e.mu.RUnlock()
	if !ok {
		return ErrUnknownSchedule
	}
	_, err := e.EnqueueRaw(ctx, occurrence(name, p))
	return err
}
