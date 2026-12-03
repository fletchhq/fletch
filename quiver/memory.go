package quiver

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

type memJob struct {
	job        *RawJob
	seq        uint64
	leaseUntil time.Time
}

// MemoryDriver keeps jobs in process memory. It implements every optional
// capability, so tests exercise the same paths as production drivers. Jobs
// do not survive the process.
type MemoryDriver struct {
	mu     sync.Mutex
	seq    uint64
	jobs   map[string]*memJob
	paused map[string]bool
	scheds map[string]*DueSchedule
	specs  map[string]string
}

var (
	_ Driver         = (*MemoryDriver)(nil)
	_ TxDriver       = (*MemoryDriver)(nil)
	_ UniqueDriver   = (*MemoryDriver)(nil)
	_ ScheduleDriver = (*MemoryDriver)(nil)
	_ AdminDriver    = (*MemoryDriver)(nil)
)

// NewMemoryDriver returns an empty MemoryDriver.
func NewMemoryDriver() *MemoryDriver {
	return &MemoryDriver{
		jobs: map[string]*memJob{}, paused: map[string]bool{},
		scheds: map[string]*DueSchedule{}, specs: map[string]string{},
	}
}

// Memory returns an in-process queue for unit tests and single-process
// development.
func Memory(opts ...Option) Queue { return New(NewMemoryDriver(), opts...) }

// Describe implements Describer.
func (m *MemoryDriver) Describe() Description { return Description{Provider: "quiver.memory"} }

func (m *MemoryDriver) put(j *RawJob) {
	m.seq++
	c := j.Clone()
	c.State = JobPending
	m.jobs[c.ID] = &memJob{job: c, seq: m.seq}
}

// Enqueue implements Driver.
func (m *MemoryDriver) Enqueue(_ context.Context, j *RawJob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.put(j)
	return nil
}

// EnqueueBatch implements Driver.
func (m *MemoryDriver) EnqueueBatch(_ context.Context, jobs []*RawJob) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, j := range jobs {
		m.put(j)
	}
	return nil
}

// holder returns the job that holds key at t, or nil.
func (m *MemoryDriver) holder(key string, t time.Time) *RawJob {
	for _, mj := range m.jobs {
		j := mj.job
		if j.UniqueKey == key && (j.State == JobPending || j.State == JobRunning || j.UniqueUntil.After(t)) {
			return j
		}
	}
	return nil
}

func (m *MemoryDriver) putUnique(j *RawJob) bool {
	if h := m.holder(j.UniqueKey, j.EnqueuedAt); h != nil {
		j.ID = h.ID
		return true
	}
	m.put(j)
	return false
}

// EnqueueUnique implements UniqueDriver.
func (m *MemoryDriver) EnqueueUnique(_ context.Context, j *RawJob) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.putUnique(j), nil
}

// MemoryTx is a transaction for MemoryDriver: its jobs are stored on
// Commit and dropped on Rollback.
type MemoryTx struct {
	d    *MemoryDriver
	mu   sync.Mutex
	jobs []*RawJob
	done bool
}

// Begin starts a MemoryTx to pass to EnqueueTx.
func (m *MemoryDriver) Begin() *MemoryTx { return &MemoryTx{d: m} }

// Commit stores the transaction's jobs.
func (tx *MemoryTx) Commit() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	if tx.done {
		return errors.New("quiver: transaction already finished")
	}
	tx.done = true
	tx.d.mu.Lock()
	defer tx.d.mu.Unlock()
	for _, j := range tx.jobs {
		if j.UniqueKey != "" {
			tx.d.putUnique(j)
		} else {
			tx.d.put(j)
		}
	}
	return nil
}

// Rollback drops the transaction's jobs.
func (tx *MemoryTx) Rollback() error {
	tx.mu.Lock()
	defer tx.mu.Unlock()
	tx.done, tx.jobs = true, nil
	return nil
}

// EnqueueTx implements TxDriver for a *MemoryTx.
func (m *MemoryDriver) EnqueueTx(_ context.Context, tx any, j *RawJob) error {
	mt, ok := tx.(*MemoryTx)
	if !ok || mt.d != m {
		return ErrNoTx
	}
	mt.mu.Lock()
	defer mt.mu.Unlock()
	if mt.done {
		return errors.New("quiver: transaction already finished")
	}
	mt.jobs = append(mt.jobs, j.Clone())
	return nil
}

func due(mj *memJob, now time.Time) bool {
	switch mj.job.State {
	case JobPending:
		return !mj.job.ScheduledAt.After(now)
	case JobRunning:
		return !mj.leaseUntil.After(now)
	}
	return false
}

func before(a, b *memJob) bool {
	if a.job.Priority != b.job.Priority {
		return a.job.Priority < b.job.Priority
	}
	if !a.job.ScheduledAt.Equal(b.job.ScheduledAt) {
		return a.job.ScheduledAt.Before(b.job.ScheduledAt)
	}
	return a.seq < b.seq
}

// Claim implements Driver.
func (m *MemoryDriver) Claim(_ context.Context, req ClaimRequest) (*RawJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var best *memJob
	for _, mj := range m.jobs {
		j := mj.job
		if !due(mj, req.Now) || m.paused[j.Queue] || !slices.Contains(req.Kinds, j.Kind) ||
			len(req.Queues) > 0 && !slices.Contains(req.Queues, j.Queue) {
			continue
		}
		if best == nil || before(mj, best) {
			best = mj
		}
	}
	if best == nil {
		return nil, nil
	}
	j := best.job
	j.State, j.StartedAt, j.Lease = JobRunning, req.Now, NewID()
	j.Attempt++
	best.leaseUntil = req.LeaseUntil
	return j.Clone(), nil
}

// current returns the stored job when j holds its live lease.
func (m *MemoryDriver) current(j *RawJob) *RawJob {
	mj := m.jobs[j.ID]
	if mj == nil || mj.job.State != JobRunning || mj.job.Lease != j.Lease {
		return nil
	}
	return mj.job
}

// Ack implements Driver.
func (m *MemoryDriver) Ack(_ context.Context, j *RawJob, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.current(j); s != nil {
		s.State, s.CompletedAt, s.Lease = JobCompleted, now, ""
		if s.UniqueFor > 0 {
			s.UniqueUntil = now.Add(s.UniqueFor)
		}
	}
	return nil
}

// Retry implements Driver.
func (m *MemoryDriver) Retry(_ context.Context, j *RawJob, at time.Time, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.current(j); s != nil {
		s.State, s.ScheduledAt, s.Error, s.Lease = JobPending, at, reason, ""
	}
	return nil
}

// Snooze implements Driver.
func (m *MemoryDriver) Snooze(_ context.Context, j *RawJob, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.current(j); s != nil {
		s.State, s.ScheduledAt, s.Lease = JobPending, at, ""
		s.Attempt = max(s.Attempt-1, 0)
	}
	return nil
}

// Bury implements Driver.
func (m *MemoryDriver) Bury(_ context.Context, j *RawJob, now time.Time, reason string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.current(j); s != nil {
		s.State, s.CompletedAt, s.Error, s.Lease = JobFailed, now, reason, ""
	}
	return nil
}

// ExtendLease implements Driver.
func (m *MemoryDriver) ExtendLease(_ context.Context, j *RawJob, until time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.current(j); s != nil {
		m.jobs[j.ID].leaseUntil = until
	}
	return nil
}

// RegisterSchedule implements ScheduleDriver.
func (m *MemoryDriver) RegisterSchedule(_ context.Context, name, spec string, next time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.scheds[name]; ok && m.specs[name] == spec {
		return nil
	}
	m.scheds[name], m.specs[name] = &DueSchedule{Name: name, Next: next}, spec
	return nil
}

// DueSchedules implements ScheduleDriver.
func (m *MemoryDriver) DueSchedules(_ context.Context, now time.Time) ([]DueSchedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []DueSchedule
	for _, s := range m.scheds {
		if !s.Next.After(now) {
			out = append(out, *s)
		}
	}
	return out, nil
}

// AdvanceSchedule implements ScheduleDriver.
func (m *MemoryDriver) AdvanceSchedule(_ context.Context, name string, from, to time.Time) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.scheds[name]
	if !ok || !s.Next.Equal(from) {
		return false, nil
	}
	s.Next = to
	return true, nil
}

// ListSchedules implements ScheduleDriver.
func (m *MemoryDriver) ListSchedules(context.Context) ([]DueSchedule, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]DueSchedule, 0, len(m.scheds))
	for _, s := range m.scheds {
		out = append(out, *s)
	}
	return out, nil
}

func matches(j *RawJob, f JobFilter) bool {
	return (f.State == "" || j.State == f.State) && (f.Kind == "" || j.Kind == f.Kind) && (f.Queue == "" || j.Queue == f.Queue)
}

// ListJobs implements AdminDriver.
func (m *MemoryDriver) ListJobs(_ context.Context, f JobFilter) ([]*RawJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := make([]*memJob, 0, len(m.jobs))
	for _, mj := range m.jobs {
		if matches(mj.job, f) {
			all = append(all, mj)
		}
	}
	slices.SortFunc(all, func(a, b *memJob) int { return cmp.Compare(b.seq, a.seq) })
	if f.Limit > 0 && len(all) > f.Limit {
		all = all[:f.Limit]
	}
	out := make([]*RawJob, len(all))
	for i, mj := range all {
		out[i] = mj.job.Clone()
	}
	return out, nil
}

// GetJob implements AdminDriver.
func (m *MemoryDriver) GetJob(_ context.Context, id string) (*RawJob, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mj := m.jobs[id]
	if mj == nil {
		return nil, ErrJobNotFound
	}
	return mj.job.Clone(), nil
}

// RetryJob implements AdminDriver.
func (m *MemoryDriver) RetryJob(_ context.Context, id string, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mj := m.jobs[id]
	if mj == nil || mj.job.State != JobFailed && mj.job.State != JobCancelled {
		return ErrJobNotFound
	}
	m.seq++
	j := mj.job
	j.State, j.Attempt, j.Error, j.ScheduledAt, j.CompletedAt = JobPending, 0, "", at, time.Time{}
	mj.seq = m.seq
	return nil
}

// CancelJob implements AdminDriver.
func (m *MemoryDriver) CancelJob(_ context.Context, id string, now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	mj := m.jobs[id]
	if mj == nil || mj.job.State != JobPending && mj.job.State != JobRunning {
		return ErrJobNotFound
	}
	mj.job.State, mj.job.CompletedAt, mj.job.Lease = JobCancelled, now, ""
	return nil
}

// DeleteJob implements AdminDriver.
func (m *MemoryDriver) DeleteJob(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.jobs[id]; !ok {
		return ErrJobNotFound
	}
	delete(m.jobs, id)
	return nil
}

// Purge implements AdminDriver.
func (m *MemoryDriver) Purge(_ context.Context, f JobFilter) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, mj := range m.jobs {
		if mj.job.State != JobRunning && matches(mj.job, f) {
			delete(m.jobs, id)
			n++
		}
	}
	return n, nil
}

// Prune implements AdminDriver.
func (m *MemoryDriver) Prune(_ context.Context, cutoff time.Time) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for id, mj := range m.jobs {
		if mj.job.State.Finished() && mj.job.CompletedAt.Before(cutoff) {
			delete(m.jobs, id)
			n++
		}
	}
	return n, nil
}

// PauseQueue implements AdminDriver.
func (m *MemoryDriver) PauseQueue(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paused[name] = true
	return nil
}

// ResumeQueue implements AdminDriver.
func (m *MemoryDriver) ResumeQueue(_ context.Context, name string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.paused, name)
	return nil
}

// QueueStats implements AdminDriver.
func (m *MemoryDriver) QueueStats(context.Context) ([]QueueStats, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	by := map[string]*QueueStats{}
	get := func(name string) *QueueStats {
		s, ok := by[name]
		if !ok {
			s = &QueueStats{Name: name, Paused: m.paused[name], Counts: map[JobState]int{}}
			by[name] = s
		}
		return s
	}
	for _, mj := range m.jobs {
		get(mj.job.Queue).Counts[mj.job.State]++
	}
	for name := range m.paused {
		get(name)
	}
	out := make([]QueueStats, 0, len(by))
	for _, s := range by {
		out = append(out, *s)
	}
	slices.SortFunc(out, func(a, b QueueStats) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}
