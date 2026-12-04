package admin

import (
	"context"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

func TestRunMiddlewareWaitsForAnUncommittedRun(t *testing.T) {
	p := New("admin", WithState(MemoryState()))
	ran := 0
	h := p.RunMiddleware()(func(context.Context, *quiver.RawJob) error {
		ran++
		return nil
	})
	ctx := context.Background()
	job := func(enqueued time.Time) *quiver.RawJob {
		return &quiver.RawJob{Kind: "k", Meta: map[string]string{runMetaKey: "run_x"}, EnqueuedAt: enqueued, Attempt: 1, MaxAttempts: 3}
	}

	if err := h(ctx, job(time.Now())); !quiver.IsSnooze(err) || ran != 0 {
		t.Fatalf("a fresh job whose run is not visible yet: err %v, handler ran %d times; want a snooze", err, ran)
	}
	if err := h(ctx, job(time.Now().Add(-runCommitGrace-time.Second))); err != nil || ran != 1 {
		t.Fatalf("a job whose run never appeared: err %v, handler ran %d times; want it to run untracked", err, ran)
	}

	if _, _, err := p.stateStore().BeginRun(ctx, RunRecord{ID: "run_x", Panel: "admin", Action: "k"}); err != nil {
		t.Fatal(err)
	}
	if err := h(ctx, job(time.Now())); err != nil || ran != 2 {
		t.Fatalf("a job whose run committed: err %v, handler ran %d times", err, ran)
	}
	if r, _ := p.stateStore().Run(ctx, "run_x"); r.State != RunSucceeded {
		t.Fatalf("run state = %s, want succeeded", r.State)
	}
}
