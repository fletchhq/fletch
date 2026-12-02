// Package quivertest is the conformance suite every quiver.Queue must pass.
package quivertest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private|dsn`)

// Clock returns the current virtual time.
type Clock = func() time.Time

// VirtualClock is a goroutine-safe clock that only moves when told to.
type VirtualClock struct {
	mu sync.Mutex
	t  time.Time
}

// Now returns the virtual time.
func (c *VirtualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// Advance moves the virtual time forward by d.
func (c *VirtualClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type emailJob struct {
	To   string `json:"to"`
	Tags []int  `json:"tags"`
}

func (emailJob) Kind() string { return "email.send" }

const jump = 2 * time.Hour // beyond the default visibility timeout and backoff cap

func wait[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// Run exercises a queue from newQueue, which must use the given clock for
// every time decision. Each subtest gets a fresh queue and clock starting at
// 2026-01-01T00:00:00Z.
func Run(t *testing.T, newQueue func(*testing.T, Clock) quiver.Queue) {
	ctx := context.Background()
	setup := func(t *testing.T) (quiver.Queue, *VirtualClock) {
		clk := &VirtualClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
		return newQueue(t, clk.Now), clk
	}
	due := func(t *testing.T, q quiver.Queue, want int) {
		t.Helper()
		n, err := q.RunDue(ctx)
		if err != nil {
			t.Fatalf("RunDue: %v", err)
		}
		if n != want {
			t.Fatalf("RunDue handled %d jobs, want %d", n, want)
		}
	}
	counter := func(q quiver.Queue, kind string, fn func(n int) error) *atomic.Int32 {
		var calls atomic.Int32
		q.HandleRaw(kind, func(_ context.Context, j quiver.Job) error {
			n := int(calls.Add(1))
			if j.Attempt < 1 || j.MaxAttempts < 1 {
				return fmt.Errorf("bad job metadata %+v", j)
			}
			if fn != nil {
				return fn(n)
			}
			return nil
		})
		return &calls
	}

	t.Run("TypedRoundTrip", func(t *testing.T) {
		q, _ := setup(t)
		var got emailJob
		quiver.Handle(q, func(_ context.Context, a emailJob) error { got = a; return nil })
		if err := quiver.Enqueue(ctx, q, emailJob{To: "a@example.com", Tags: []int{1, 2}}); err != nil {
			t.Fatal(err)
		}
		due(t, q, 1)
		if got.To != "a@example.com" || len(got.Tags) != 2 || got.Tags[1] != 2 {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("DeliveredOnceAfterSuccess", func(t *testing.T) {
		q, clk := setup(t)
		calls := counter(q, "k", nil)
		_ = q.EnqueueRaw(ctx, "k", []byte("x"), quiver.EnqueueOptions{})
		due(t, q, 1)
		due(t, q, 0)
		clk.Advance(jump)
		due(t, q, 0)
		if calls.Load() != 1 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("FIFOForJobsDueTogether", func(t *testing.T) {
		q, _ := setup(t)
		var order []string
		q.HandleRaw("k", func(_ context.Context, j quiver.Job) error { order = append(order, string(j.Payload)); return nil })
		for _, p := range []string{"1", "2", "3", "4"} {
			_ = q.EnqueueRaw(ctx, "k", []byte(p), quiver.EnqueueOptions{})
		}
		due(t, q, 4)
		if fmt.Sprint(order) != "[1 2 3 4]" {
			t.Fatalf("order = %v", order)
		}
	})

	t.Run("RetryWithBackoff", func(t *testing.T) {
		q, clk := setup(t)
		calls := counter(q, "k", func(n int) error {
			if n < 3 {
				return errors.New("flaky")
			}
			return nil
		})
		_ = q.EnqueueRaw(ctx, "k", nil, quiver.EnqueueOptions{})
		due(t, q, 1)
		due(t, q, 0)
		clk.Advance(jump)
		due(t, q, 1)
		due(t, q, 0)
		clk.Advance(jump)
		due(t, q, 1)
		clk.Advance(jump)
		due(t, q, 0)
		if calls.Load() != 3 {
			t.Fatalf("calls = %d, want 3", calls.Load())
		}
	})

	t.Run("MaxAttemptsThenBuried", func(t *testing.T) {
		q, clk := setup(t)
		calls := counter(q, "k", func(int) error { return errors.New("always") })
		_ = quiver.Enqueue(ctx, q, rawKind("k"), quiver.MaxAttempts(2))
		for range 5 {
			want := 0
			if calls.Load() < 2 {
				want = 1
			}
			due(t, q, want)
			clk.Advance(jump)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})

	t.Run("PanicIsAFailure", func(t *testing.T) {
		q, clk := setup(t)
		calls := counter(q, "k", func(n int) error {
			if n == 1 {
				panic("boom")
			}
			return nil
		})
		_ = q.EnqueueRaw(ctx, "k", nil, quiver.EnqueueOptions{})
		due(t, q, 1)
		clk.Advance(jump)
		due(t, q, 1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("RedeliveryAfterVisibilityTimeout", func(t *testing.T) {
		q, clk := setup(t)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		q.HandleRaw("slow", func(context.Context, quiver.Job) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil
		})
		_ = q.EnqueueRaw(ctx, "slow", nil, quiver.EnqueueOptions{})
		first := make(chan error, 1)
		go func() { _, err := q.RunDue(ctx); first <- err }()
		wait(t, started, "first delivery")

		due(t, q, 0)
		clk.Advance(jump)
		due(t, q, 1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want redelivery", calls.Load())
		}
		close(release)
		if err := wait(t, first, "first worker"); err != nil {
			t.Fatal(err)
		}
		clk.Advance(jump)
		due(t, q, 0)
	})

	t.Run("ScheduledAtAndIn", func(t *testing.T) {
		q, clk := setup(t)
		calls := counter(q, "k", nil)
		_ = quiver.Enqueue(ctx, q, rawKind("k"), quiver.In(10*time.Minute))
		_ = quiver.Enqueue(ctx, q, rawKind("k"), quiver.At(clk.Now().Add(time.Hour)))
		due(t, q, 0)
		clk.Advance(9 * time.Minute)
		due(t, q, 0)
		clk.Advance(time.Minute)
		due(t, q, 1)
		clk.Advance(49 * time.Minute)
		due(t, q, 0)
		clk.Advance(time.Minute)
		due(t, q, 1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("UnhandledKindWaitsForHandler", func(t *testing.T) {
		q, _ := setup(t)
		other := counter(q, "other", nil)
		_ = q.EnqueueRaw(ctx, "late", nil, quiver.EnqueueOptions{})
		due(t, q, 0)
		late := counter(q, "late", nil)
		due(t, q, 1)
		if late.Load() != 1 || other.Load() != 0 {
			t.Fatalf("late=%d other=%d", late.Load(), other.Load())
		}
	})

	t.Run("EverySchedules", func(t *testing.T) {
		q, clk := setup(t)
		var interval, cron atomic.Int32
		if err := quiver.Every(q, "tick", quiver.Interval(time.Minute), func(context.Context) error { interval.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		sched, err := quiver.Cron("*/5 * * * *")
		if err != nil {
			t.Fatal(err)
		}
		if err := quiver.Every(q, "cron", sched, func(context.Context) error { cron.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		due(t, q, 0)
		clk.Advance(59 * time.Second)
		due(t, q, 0)
		clk.Advance(time.Second)
		due(t, q, 1)
		clk.Advance(4 * time.Minute)
		due(t, q, 2)
		if interval.Load() != 2 || cron.Load() != 1 {
			t.Fatalf("interval=%d cron=%d", interval.Load(), cron.Load())
		}
		clk.Advance(3 * time.Hour)
		due(t, q, 2)
		due(t, q, 0)
		if interval.Load() != 3 || cron.Load() != 2 {
			t.Fatalf("missed runs were replayed: interval=%d cron=%d", interval.Load(), cron.Load())
		}
	})

	t.Run("EveryFailureDoesNotBreakSchedule", func(t *testing.T) {
		q, clk := setup(t)
		var calls atomic.Int32
		_ = quiver.Every(q, "bad", quiver.Interval(time.Minute), func(context.Context) error {
			if calls.Add(1) == 1 {
				return errors.New("fail once")
			}
			return nil
		})
		due(t, q, 0)
		clk.Advance(time.Minute)
		due(t, q, 1)
		clk.Advance(time.Minute)
		due(t, q, 1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("EveryRejectsBadInput", func(t *testing.T) {
		q, _ := setup(t)
		fn := func(context.Context) error { return nil }
		if err := quiver.Every(q, "x", quiver.Interval(0), fn); err == nil {
			t.Error("zero interval accepted")
		}
		if err := quiver.Every(q, "", quiver.Interval(time.Second), fn); err == nil {
			t.Error("empty name accepted")
		}
	})

	t.Run("CanceledContext", func(t *testing.T) {
		q, _ := setup(t)
		c, cancel := context.WithCancel(ctx)
		cancel()
		if err := q.EnqueueRaw(c, "k", nil, quiver.EnqueueOptions{}); err == nil {
			t.Error("EnqueueRaw on canceled context succeeded")
		}
		if _, err := q.RunDue(c); err == nil {
			t.Error("RunDue on canceled context succeeded")
		}
	})

	t.Run("ConcurrentEnqueue", func(t *testing.T) {
		q, _ := setup(t)
		calls := counter(q, "k", nil)
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 5 {
					if err := q.EnqueueRaw(ctx, "k", nil, quiver.EnqueueOptions{}); err != nil {
						t.Error(err)
					}
				}
			}()
		}
		wg.Wait()
		due(t, q, 40)
		if calls.Load() != 40 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("RunDeliversAndShutsDownGracefully", func(t *testing.T) {
		q, _ := setup(t)
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan error, 1)
		q.HandleRaw("k", func(hctx context.Context, _ quiver.Job) error {
			close(started)
			<-release
			finished <- hctx.Err()
			return nil
		})
		_ = q.EnqueueRaw(ctx, "k", nil, quiver.EnqueueOptions{})

		runCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		ran := make(chan error, 1)
		go func() { ran <- q.Run(runCtx) }()
		wait(t, started, "job delivery by Run")
		cancel()
		select {
		case <-ran:
			t.Fatal("Run returned while a handler was still running")
		case <-time.After(150 * time.Millisecond):
		}
		close(release)
		if err := wait(t, finished, "handler"); err != nil {
			t.Fatalf("in-flight handler was canceled: %v", err)
		}
		if err := wait(t, ran, "Run to return"); err != nil {
			t.Fatalf("Run = %v", err)
		}
		due(t, q, 0)
	})

	t.Run("RunStopsWhenIdle", func(t *testing.T) {
		q, _ := setup(t)
		counter(q, "k", nil)
		runCtx, cancel := context.WithCancel(ctx)
		ran := make(chan error, 1)
		go func() { ran <- q.Run(runCtx) }()
		time.Sleep(50 * time.Millisecond)
		cancel()
		if err := wait(t, ran, "Run to return"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("DescribeRedaction", func(t *testing.T) {
		q, _ := setup(t)
		d := q.Describe()
		if d.Provider == "" {
			t.Fatal("empty provider")
		}
		for k, v := range d.Settings {
			if sensitive.MatchString(k) && v != quiver.Redacted && v != "" {
				t.Errorf("setting %q leaks %q", k, v)
			}
		}
	})
}

type rawKind string

func (k rawKind) Kind() string { return string(k) }
