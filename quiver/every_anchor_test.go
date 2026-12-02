package quiver_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
)

func TestEveryCountsFromRegistrationNotFirstRunDue(t *testing.T) {
	clock := &quivertest.VirtualClock{}
	q := quiver.Memory(quiver.WithClock(clock.Now))
	var runs atomic.Int32
	if err := quiver.Every(q, "x", quiver.Interval(5*time.Minute), func(context.Context) error { runs.Add(1); return nil }); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour)
	ctx := context.Background()
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("first RunDue an hour after Every ran %d times, want 1", got)
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	clock.Advance(4 * time.Minute)
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("missed occurrences replayed: %d runs", got)
	}
	clock.Advance(time.Minute)
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if got := runs.Load(); got != 2 {
		t.Fatalf("next occurrence 5m after the catch-up: %d runs, want 2", got)
	}
}
