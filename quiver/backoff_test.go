package quiver_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
)

type checkJob struct{}

func (checkJob) Kind() string { return "check" }

type sendJob struct{}

func (sendJob) Kind() string { return "send" }

func TestBackoffIsPerJobKind(t *testing.T) {
	clock := &quivertest.VirtualClock{}
	q := quiver.Memory(quiver.WithClock(clock.Now), quiver.WithBackoff(func(int) time.Duration { return time.Second }))
	steps := []time.Duration{2 * time.Minute, 10 * time.Minute, 30 * time.Minute}
	if err := quiver.Backoff[checkJob](q, func(attempt int) time.Duration { return steps[attempt-1] }); err != nil {
		t.Fatal(err)
	}
	var checks, sends atomic.Int32
	fail := errors.New("not yet")
	quiver.Handle(q, func(context.Context, *quiver.Job[checkJob]) error { checks.Add(1); return fail })
	quiver.Handle(q, func(context.Context, *quiver.Job[sendJob]) error { sends.Add(1); return fail })
	ctx := context.Background()
	if _, err := quiver.Enqueue(ctx, q, checkJob{}, quiver.MaxAttempts(4)); err != nil {
		t.Fatal(err)
	}
	if _, err := quiver.Enqueue(ctx, q, sendJob{}, quiver.MaxAttempts(4)); err != nil {
		t.Fatal(err)
	}
	run := func() {
		t.Helper()
		if _, err := q.RunDue(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run()
	clock.Advance(time.Second)
	run()
	if checks.Load() != 1 || sends.Load() != 2 {
		t.Fatalf("after 1s: checks=%d sends=%d, want 1 and 2", checks.Load(), sends.Load())
	}
	elapsed, failedAt := time.Second, time.Duration(0)
	advanceTo := func(at time.Duration) {
		clock.Advance(at - elapsed)
		elapsed = at
	}
	for i, d := range steps {
		advanceTo(failedAt + d - time.Second)
		run()
		if got := checks.Load(); got != int32(i+1) {
			t.Fatalf("check retried before its %v backoff: %d runs", d, got)
		}
		advanceTo(failedAt + d)
		run()
		if got := checks.Load(); got != int32(i+2) {
			t.Fatalf("check not retried after %v: %d runs", d, got)
		}
		failedAt += d
	}

	if err := quiver.Backoff[checkJob](q, nil); err != nil {
		t.Fatal(err)
	}
	if err := quiver.Backoff[checkJob](noPeriodic{}, nil); err != quiver.ErrNoKindBackoff {
		t.Fatalf("err = %v", err)
	}
}
