package quiver

import (
	"cmp"
	"context"
	"slices"
	"sync"
	"time"
)

type memJob struct {
	job        Job
	visibleAt  time.Time
	seq        uint64
	dead       bool
	running    bool
	err        string
	enqueuedAt time.Time
	finishedAt time.Time
}

type memSchedule struct {
	spec string
	next time.Time
}

// memCompletedKeep is how many completed jobs the memory queue remembers
// for development tools.
const memCompletedKeep = 100

type memoryBackend struct {
	now       func() time.Time
	mu        sync.Mutex
	seq       uint64
	jobs      map[string]*memJob
	completed []*memJob
	scheds    map[string]*memSchedule
}

// Memory returns an in-process queue for fast unit tests and single-process
// development. Jobs do not survive the process.
func Memory(opts ...Option) Queue {
	cfg := NewConfig(opts...)
	b := &memoryBackend{now: cfg.Clock, jobs: map[string]*memJob{}, scheds: map[string]*memSchedule{}}
	return NewQueue(b, cfg, Description{Provider: "quiver.memory"})
}

func (m *memoryBackend) clock() time.Time {
	if m.now == nil {
		return time.Now()
	}
	return m.now()
}

func (m *memoryBackend) Enqueue(_ context.Context, j Job, runAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.enqueueLocked(j, runAt)
	return nil
}

func (m *memoryBackend) enqueueLocked(j Job, runAt time.Time) {
	m.seq++
	m.jobs[j.ID] = &memJob{job: j, visibleAt: runAt, seq: m.seq, enqueuedAt: m.clock()}
}

func (m *memoryBackend) EnqueueUnique(_ context.Context, j Job, runAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, mj := range m.jobs {
		if !mj.dead && mj.job.UniqueKey == j.UniqueKey {
			return nil
		}
	}
	m.enqueueLocked(j, runAt)
	return nil
}

func (m *memoryBackend) ExtendLease(_ context.Context, j Job, now time.Time, lease time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mj := m.current(j); mj != nil && mj.running {
		mj.visibleAt = now.Add(lease)
	}
	return nil
}

func (m *memoryBackend) Claim(_ context.Context, kinds []string, now time.Time, lease time.Duration) (Job, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *memJob
	for _, mj := range m.jobs {
		if mj.dead || mj.visibleAt.After(now) || !contains(kinds, mj.job.Kind) {
			continue
		}
		if best == nil || mj.visibleAt.Before(best.visibleAt) || mj.visibleAt.Equal(best.visibleAt) && mj.seq < best.seq {
			best = mj
		}
	}
	if best == nil {
		return Job{}, false, nil
	}
	best.job.Attempt++
	best.visibleAt = now.Add(lease)
	best.running = true
	out := best.job
	out.Payload = append([]byte(nil), out.Payload...)
	return out, true, nil
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func (m *memoryBackend) current(j Job) *memJob {
	mj := m.jobs[j.ID]
	if mj == nil || mj.job.Attempt != j.Attempt {
		return nil
	}
	return mj
}

func (m *memoryBackend) Ack(_ context.Context, j Job) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mj := m.current(j); mj != nil {
		delete(m.jobs, j.ID)
		mj.running, mj.err, mj.finishedAt = false, "", m.clock()
		if len(m.completed) == memCompletedKeep {
			m.completed = slices.Delete(m.completed, 0, 1)
		}
		m.completed = append(m.completed, mj)
	}
	return nil
}

func (m *memoryBackend) Retry(_ context.Context, j Job, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mj := m.current(j); mj != nil {
		mj.visibleAt = at
		mj.running = false
	}
	return nil
}

func (m *memoryBackend) RecordFailure(_ context.Context, j Job, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mj := m.current(j); mj != nil {
		mj.err = reason
	}
	return nil
}

func (m *memoryBackend) Bury(_ context.Context, j Job, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mj := m.current(j); mj != nil {
		mj.dead, mj.running, mj.err, mj.finishedAt = true, false, reason, m.clock()
	}
	return nil
}

func (m *memoryBackend) RegisterSchedule(_ context.Context, name, spec string, next time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s, ok := m.scheds[name]; ok && s.spec == spec {
		return nil
	}
	m.scheds[name] = &memSchedule{spec: spec, next: next}
	return nil
}

func (m *memoryBackend) DueSchedules(_ context.Context, now time.Time) ([]DueSchedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []DueSchedule
	for name, s := range m.scheds {
		if !s.next.After(now) {
			out = append(out, DueSchedule{Name: name, Next: s.next})
		}
	}
	return out, nil
}

func (m *memoryBackend) AdvanceSchedule(_ context.Context, name string, from, to time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.scheds[name]
	if !ok || !s.next.Equal(from) {
		return false, nil
	}
	s.next = to
	return true, nil
}

func (m *memoryBackend) ListSchedules(context.Context) ([]DueSchedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]DueSchedule, 0, len(m.scheds))
	for name, s := range m.scheds {
		out = append(out, DueSchedule{Name: name, Next: s.next})
	}
	return out, nil
}

// state is where mj is at now. A claimed job whose lease ran out is pending
// again: the next Claim takes it.
func (mj *memJob) state(now time.Time) JobState {
	switch {
	case mj.dead:
		return JobFailed
	case !mj.finishedAt.IsZero():
		return JobCompleted
	case mj.running && mj.visibleAt.After(now):
		return JobRunning
	}
	return JobPending
}

func (mj *memJob) info(now time.Time) JobInfo {
	return JobInfo{
		ID: mj.job.ID, Kind: mj.job.Kind, State: mj.state(now),
		Payload: rawJSON(mj.job.Payload), Attempt: mj.job.Attempt, MaxAttempts: mj.job.MaxAttempts,
		Error: mj.err, EnqueuedAt: mj.enqueuedAt, RunAt: mj.visibleAt, FinishedAt: mj.finishedAt,
	}
}

func (m *memoryBackend) all() []*memJob {
	out := make([]*memJob, 0, len(m.jobs)+len(m.completed))
	for _, mj := range m.jobs {
		out = append(out, mj)
	}
	out = append(out, m.completed...)
	return out
}

func (m *memoryBackend) ListJobs(_ context.Context, q JobQuery, now time.Time) ([]JobInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := m.all()
	slices.SortFunc(all, func(a, b *memJob) int { return cmp.Compare(b.seq, a.seq) })
	var out []JobInfo
	for _, mj := range all {
		if q.Limit > 0 && len(out) == q.Limit {
			break
		}
		if q.Kind != "" && mj.job.Kind != q.Kind || q.State != "" && mj.state(now) != q.State {
			continue
		}
		out = append(out, mj.info(now))
	}
	return out, nil
}

func (m *memoryBackend) CountJobs(_ context.Context, now time.Time) (map[JobState]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[JobState]int{JobPending: 0, JobRunning: 0, JobFailed: 0, JobCompleted: 0}
	for _, mj := range m.all() {
		out[mj.state(now)]++
	}
	return out, nil
}

func (m *memoryBackend) RequeueJob(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mj := m.jobs[id]
	if mj == nil || !mj.dead {
		return ErrJobNotFound
	}
	m.seq++
	mj.dead, mj.err, mj.finishedAt, mj.visibleAt, mj.seq = false, "", time.Time{}, at, m.seq
	mj.job.Attempt = 0
	return nil
}

func (m *memoryBackend) DeleteJob(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[id]; ok {
		delete(m.jobs, id)
		return nil
	}
	for i, mj := range m.completed {
		if mj.job.ID == id {
			m.completed = slices.Delete(m.completed, i, i+1)
			return nil
		}
	}
	return ErrJobNotFound
}

func (m *memoryBackend) PurgeJobs(_ context.Context, kind string, state JobState, now time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	match := func(mj *memJob) bool {
		s := mj.state(now)
		return (kind == "" || mj.job.Kind == kind) && s != JobRunning && (state == "" || s == state)
	}
	n := 0
	for id, mj := range m.jobs {
		if match(mj) {
			delete(m.jobs, id)
			n++
		}
	}
	kept := m.completed[:0]
	for _, mj := range m.completed {
		if match(mj) {
			n++
			continue
		}
		kept = append(kept, mj)
	}
	clear(m.completed[len(kept):])
	m.completed = kept
	return n, nil
}
