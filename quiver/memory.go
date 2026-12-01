package quiver

import (
	"context"
	"sync"
	"time"
)

type memJob struct {
	job       Job
	visibleAt time.Time
	seq       uint64
	dead      bool
}

type memSchedule struct {
	spec string
	next time.Time
}

type memoryBackend struct {
	mu     sync.Mutex
	seq    uint64
	jobs   map[string]*memJob
	scheds map[string]*memSchedule
}

// Memory returns an in-process queue for fast unit tests and single-process
// development. Jobs do not survive the process.
func Memory(opts ...Option) Queue {
	b := &memoryBackend{jobs: map[string]*memJob{}, scheds: map[string]*memSchedule{}}
	return NewQueue(b, NewConfig(opts...), Description{Provider: "quiver.memory"})
}

func (m *memoryBackend) Enqueue(_ context.Context, j Job, runAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	m.jobs[j.ID] = &memJob{job: j, visibleAt: runAt, seq: m.seq}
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
	if m.current(j) != nil {
		delete(m.jobs, j.ID)
	}
	return nil
}

func (m *memoryBackend) Retry(_ context.Context, j Job, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mj := m.current(j); mj != nil {
		mj.visibleAt = at
	}
	return nil
}

func (m *memoryBackend) Bury(_ context.Context, j Job, _ string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if mj := m.current(j); mj != nil {
		mj.dead = true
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
