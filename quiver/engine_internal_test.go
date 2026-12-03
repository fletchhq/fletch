package quiver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type flakyEnqueue struct {
	*MemoryDriver
	failures atomic.Int32
}

func (f *flakyEnqueue) Enqueue(ctx context.Context, j *RawJob) error {
	if f.failures.Add(-1) >= 0 {
		return errors.New("transient enqueue failure")
	}
	return f.MemoryDriver.Enqueue(ctx, j)
}

func TestScheduledRunSurvivesTransientEnqueueFailure(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	fb := &flakyEnqueue{MemoryDriver: NewMemoryDriver()}
	q := New(fb, WithClock(clock))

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
