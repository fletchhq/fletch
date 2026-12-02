package quiver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type flakyEnqueue struct {
	Backend
	failures atomic.Int32
}

func (f *flakyEnqueue) Enqueue(ctx context.Context, j Job, runAt time.Time) error {
	if f.failures.Add(-1) >= 0 {
		return errors.New("transient enqueue failure")
	}
	return f.Backend.Enqueue(ctx, j, runAt)
}

func TestScheduledRunSurvivesTransientEnqueueFailure(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	mem := &memoryBackend{jobs: map[string]*memJob{}, scheds: map[string]*memSchedule{}}
	fb := &flakyEnqueue{Backend: mem}
	q := NewQueue(fb, NewConfig(WithClock(clock)), Description{Provider: "test"})

	var runs atomic.Int32
	if err := Every(q, "tick", Interval(time.Minute), func(context.Context) error { runs.Add(1); return nil }); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	fb.failures.Store(1)
	if _, err := q.RunDue(ctx); err == nil {
		t.Fatal("expected transient enqueue error")
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs = %d, want 1", got)
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("runs after extra tick = %d, want 1", got)
	}
}
