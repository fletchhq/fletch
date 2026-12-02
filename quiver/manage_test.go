package quiver_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type mailJob struct {
	To string `json:"to"`
}

func (mailJob) Kind() string { return "mailer" }

func TestManagerMemory(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{t: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)}
	q := quiver.Memory(quiver.WithClock(clock.Now), quiver.WithBackoff(func(int) time.Duration { return time.Minute }))
	m, ok := q.(quiver.Manager)
	if !ok {
		t.Fatal("the memory queue does not implement Manager")
	}
	fail := true
	quiver.Handle(q, func(_ context.Context, a mailJob) error {
		if fail && a.To == "bad" {
			return errors.New("smtp down")
		}
		return nil
	})
	for _, to := range []string{"ok", "bad"} {
		if err := quiver.Enqueue(ctx, q, mailJob{To: to}, quiver.MaxAttempts(2)); err != nil {
			t.Fatal(err)
		}
	}
	if err := quiver.Enqueue(ctx, q, mailJob{To: "later"}, quiver.In(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	pending, _ := m.Jobs(ctx, quiver.JobQuery{State: quiver.JobPending})
	if len(pending) != 2 {
		t.Fatalf("pending = %+v, want the retrying job and the delayed one", pending)
	}
	var retrying quiver.JobInfo
	for _, j := range pending {
		if j.Attempt == 1 {
			retrying = j
		}
	}
	if retrying.Error != "smtp down" || string(retrying.Payload) != `{"to":"bad"}` {
		t.Errorf("retrying job = %+v, want its last error and JSON payload", retrying)
	}
	clock.Add(time.Minute)
	q.RunDue(ctx)
	failed, _ := m.Jobs(ctx, quiver.JobQuery{State: quiver.JobFailed})
	if len(failed) != 1 || failed[0].Error != "smtp down" || failed[0].Attempt != 2 || failed[0].FinishedAt.IsZero() {
		t.Fatalf("failed = %+v", failed)
	}
	counts, _ := m.JobCounts(ctx)
	if counts[quiver.JobCompleted] != 1 || counts[quiver.JobFailed] != 1 || counts[quiver.JobPending] != 1 || counts[quiver.JobRunning] != 0 {
		t.Errorf("counts = %v", counts)
	}

	if err := m.Retry(ctx, "no-such-job"); !errors.Is(err, quiver.ErrJobNotFound) {
		t.Errorf("Retry(unknown) = %v", err)
	}
	if err := m.Retry(ctx, pending[0].ID); pending[0].ID == failed[0].ID || !errors.Is(err, quiver.ErrJobNotFound) {
		t.Errorf("Retry(pending job) = %v, want ErrJobNotFound", err)
	}
	fail = false
	if err := m.Retry(ctx, failed[0].ID); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.RunDue(ctx); n != 1 {
		t.Errorf("RunDue after Retry handled %d jobs, want 1", n)
	}
	if counts, _ := m.JobCounts(ctx); counts[quiver.JobCompleted] != 2 || counts[quiver.JobFailed] != 0 {
		t.Errorf("counts after retry = %v", counts)
	}

	done, _ := m.Jobs(ctx, quiver.JobQuery{State: quiver.JobCompleted, Limit: 1})
	if len(done) != 1 {
		t.Fatalf("Limit 1 gave %d jobs", len(done))
	}
	if err := m.Delete(ctx, done[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := m.Delete(ctx, done[0].ID); !errors.Is(err, quiver.ErrJobNotFound) {
		t.Errorf("second Delete = %v", err)
	}
	n, err := m.Purge(ctx, "mailer", "")
	if err != nil || n != 2 {
		t.Errorf("Purge = %d, %v; want the delayed and one completed job", n, err)
	}
	if all, _ := m.Jobs(ctx, quiver.JobQuery{}); len(all) != 0 {
		t.Errorf("after purge: %+v", all)
	}
}

func TestManagerRunning(t *testing.T) {
	ctx := context.Background()
	q := quiver.Memory()
	m := q.(quiver.Manager)
	started, release := make(chan struct{}), make(chan struct{})
	quiver.Handle(q, func(context.Context, mailJob) error {
		close(started)
		<-release
		return nil
	})
	quiver.Enqueue(ctx, q, mailJob{})
	done := make(chan struct{})
	go func() { q.RunDue(ctx); close(done) }()
	<-started
	running, _ := m.Jobs(ctx, quiver.JobQuery{State: quiver.JobRunning})
	if len(running) != 1 || running[0].Attempt != 1 {
		t.Errorf("running = %+v", running)
	}
	if n, _ := m.Purge(ctx, "", ""); n != 0 {
		t.Errorf("Purge removed %d running jobs", n)
	}
	if _, err := m.Purge(ctx, "", quiver.JobRunning); err == nil {
		t.Error("Purge(running) succeeded")
	}
	close(release)
	<-done
}

func TestManagerSchedules(t *testing.T) {
	ctx := context.Background()
	clock := &fakeClock{t: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)}
	q := quiver.Memory(quiver.WithClock(clock.Now))
	m := q.(quiver.Manager)
	runs := 0
	if err := quiver.Every(q, "digest", quiver.Interval(time.Hour), func(context.Context) error { runs++; return nil }); err != nil {
		t.Fatal(err)
	}
	states, err := m.ScheduleStates(ctx)
	want := clock.Now().Add(time.Hour)
	if err != nil || len(states) != 1 || states[0].Name != "digest" || states[0].Spec != "interval:1h0m0s" || !states[0].Next.Equal(want) {
		t.Fatalf("ScheduleStates = %+v, %v", states, err)
	}
	if err := m.RunScheduleNow(ctx, "nope"); !errors.Is(err, quiver.ErrUnknownSchedule) {
		t.Errorf("RunScheduleNow(unknown) = %v", err)
	}
	if err := m.RunScheduleNow(ctx, "digest"); err != nil {
		t.Fatal(err)
	}
	pending, _ := m.Jobs(ctx, quiver.JobQuery{State: quiver.JobPending})
	if len(pending) != 1 || pending[0].Schedule != "digest" {
		t.Errorf("pending = %+v, want one run of digest", pending)
	}
	q.RunDue(ctx)
	if runs != 1 {
		t.Errorf("runs = %d, want 1", runs)
	}
	if states, _ := m.ScheduleStates(ctx); !states[0].Next.Equal(want) {
		t.Errorf("RunScheduleNow moved the next run to %v", states[0].Next)
	}
}
