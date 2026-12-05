package quiver_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
)

type slowArgs struct{}

func (slowArgs) Kind() string { return "slow" }

func (slowArgs) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{Timeout: 20 * time.Millisecond, Backoff: func(int) time.Duration { return 7 * time.Minute }}
}

func TestJobDefaultsTimeoutAndBackoffApplyPerKind(t *testing.T) {
	ctx := context.Background()
	clk := quivertest.NewVirtualClock(quivertest.Start)
	q := quiver.Memory(quiver.WithClock(clk.Now))
	var calls atomic.Int32
	var sawDeadline atomic.Bool
	quiver.Handle(q, func(ctx context.Context, _ *quiver.Job[slowArgs]) error {
		calls.Add(1)
		<-ctx.Done()
		sawDeadline.Store(errors.Is(ctx.Err(), context.DeadlineExceeded))
		return ctx.Err()
	})
	if _, err := quiver.Enqueue(ctx, q, slowArgs{}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if !sawDeadline.Load() {
		t.Fatal("JobDefaults.Timeout did not bound the handler")
	}
	clk.Advance(7*time.Minute - time.Second)
	_, _ = q.RunDue(ctx)
	if calls.Load() != 1 {
		t.Fatal("retried before the kind's 7m backoff")
	}
	clk.Advance(time.Second)
	_, _ = q.RunDue(ctx)
	if calls.Load() != 2 {
		t.Fatalf("calls = %d, want a retry after 7m", calls.Load())
	}
}

type orderArgs struct {
	N int `json:"n"`
}

func (orderArgs) Kind() string { return "order" }

type orderWorker struct{ got chan int }

func (w orderWorker) Work(_ context.Context, j *quiver.Job[orderArgs]) error {
	w.got <- j.Args.N
	return nil
}

func TestHandleWorkerAndUndecodablePayloadIsDiscarded(t *testing.T) {
	ctx := context.Background()
	q := quiver.Memory()
	w := orderWorker{got: make(chan int, 1)}
	quiver.HandleWorker[orderArgs](q, w)
	if _, err := quiver.Enqueue(ctx, q, orderArgs{N: 3}); err != nil {
		t.Fatal(err)
	}
	ids, err := q.EnqueueRaw(ctx, quiver.EnqueueItem{Kind: "order", Payload: []byte(`{"n":"three"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 2 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	if got := <-w.got; got != 3 {
		t.Fatalf("worker got %d", got)
	}
	j, err := q.(quiver.Manager).Job(ctx, ids[0])
	if err != nil || j.State != quiver.JobFailed || j.Attempt != 1 || !strings.Contains(j.Error, "decode order") {
		t.Fatalf("bad payload job = %+v, %v", j, err)
	}
	if _, err := q.EnqueueRaw(ctx, quiver.EnqueueItem{Kind: "order", Payload: []byte("not json")}); err == nil {
		t.Fatal("non-JSON payload accepted")
	}
}

func TestMiddlewareOrderRecoverAndLogger(t *testing.T) {
	ctx := context.Background()
	var buf bytes.Buffer
	var order []string
	tag := func(name string) quiver.Middleware {
		return func(next quiver.HandlerFunc) quiver.HandlerFunc {
			return func(ctx context.Context, j *quiver.RawJob) error {
				order = append(order, name)
				return next(ctx, j)
			}
		}
	}
	q := quiver.Memory(quiver.Use(tag("outer"), quiver.Logger(slog.New(slog.NewTextHandler(&buf, nil)))))
	q.Use(quiver.Recover(), tag("inner"))
	q.HandleRaw("boom", func(context.Context, *quiver.RawJob) error { panic("kaboom") })
	ids, _ := q.EnqueueRaw(ctx, quiver.EnqueueItem{Kind: "boom", Options: quiver.EnqueueOptions{MaxAttempts: 1}})
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "outer,inner" {
		t.Fatalf("order = %v", order)
	}
	j, _ := q.(quiver.Manager).Job(ctx, ids[0])
	if !strings.Contains(j.Error, "kaboom") || !strings.Contains(j.Error, "goroutine") {
		t.Fatalf("Recover kept no stack: %q", j.Error)
	}
	if out := buf.String(); !strings.Contains(out, "quiver: job failed") || !strings.Contains(out, "kind=boom") {
		t.Fatalf("log = %q", out)
	}
}

// plainDriver hides every optional capability of the memory driver.
type plainDriver struct{ quiver.Driver }

// narrowDriver claims fewer capabilities than it implements.
type narrowDriver struct{ *quiver.MemoryDriver }

func (narrowDriver) Describe() quiver.Description {
	return quiver.Description{Provider: "narrow", Capabilities: []string{"admin"}}
}

func TestCapabilitiesFollowTheDriver(t *testing.T) {
	ctx := context.Background()
	plain := quiver.New(plainDriver{quiver.NewMemoryDriver()})
	if d := plain.Describe(); len(d.Capabilities) != 0 || d.Provider != "quiver" {
		t.Fatalf("plain = %+v", d)
	}
	if _, err := quiver.Enqueue(ctx, plain, orderArgs{}, quiver.Unique("k")); !errors.Is(err, quiver.ErrNoUnique) {
		t.Fatalf("unique = %v", err)
	}
	if err := quiver.Every(plain, "x", quiver.Interval(time.Minute), func(context.Context) error { return nil }); !errors.Is(err, quiver.ErrNoPeriodic) {
		t.Fatalf("every = %v", err)
	}
	if _, err := plain.(quiver.Manager).Jobs(ctx, quiver.JobFilter{}); !errors.Is(err, quiver.ErrNotManaged) {
		t.Fatalf("jobs = %v", err)
	}
	narrow := quiver.New(narrowDriver{quiver.NewMemoryDriver()})
	if d := narrow.Describe(); strings.Join(d.Capabilities, ",") != "admin" || d.Provider != "narrow" {
		t.Fatalf("narrow = %+v", d)
	}
	if _, err := quiver.Enqueue(ctx, narrow, orderArgs{}, quiver.Unique("k")); !errors.Is(err, quiver.ErrNoUnique) {
		t.Fatalf("narrowed unique = %v", err)
	}
	full := quiver.Memory().Describe()
	if strings.Join(full.Capabilities, ",") != "tx,unique,schedule,admin" {
		t.Fatalf("memory caps = %v", full.Capabilities)
	}
	withSched := quiver.New(plainDriver{quiver.NewMemoryDriver()}, quiver.WithScheduleDriver(quiver.NewMemoryDriver()))
	if err := quiver.Every(withSched, "x", quiver.Interval(time.Minute), func(context.Context) error { return nil }); err != nil {
		t.Fatalf("paired schedule driver: %v", err)
	}
}

func TestRunWakesOnEnqueue(t *testing.T) {
	q := quiver.Memory(quiver.WithPollInterval(time.Hour))
	ran := make(chan struct{}, 1)
	q.HandleRaw("ping", func(context.Context, *quiver.RawJob) error { ran <- struct{}{}; return nil })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = q.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)
	if _, err := q.EnqueueRaw(context.Background(), quiver.EnqueueItem{Kind: "ping"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ran:
	case <-time.After(2 * time.Second):
		t.Fatal("an idle lane slept through an enqueue instead of waking")
	}
}

type laneJob struct{}

func (laneJob) Kind() string { return "lane" }

func TestWorkQueuesLimitsRun(t *testing.T) {
	q := quiver.Memory(quiver.WithPollInterval(5*time.Millisecond), quiver.Queues(quiver.QueueConfig{Name: "critical", Concurrency: 1}))
	sel, ok := q.(quiver.QueueSelector)
	if !ok {
		t.Fatal("the queue does not implement QueueSelector")
	}
	var mu sync.Mutex
	ran := map[string]int{}
	quiver.Handle(q, func(_ context.Context, j *quiver.Job[laneJob]) error {
		mu.Lock()
		ran[j.Queue]++
		mu.Unlock()
		return nil
	})
	for _, name := range []string{"critical", "default"} {
		if _, err := quiver.Enqueue(t.Context(), q, laneJob{}, quiver.OnQueue(name)); err != nil {
			t.Fatal(err)
		}
	}
	sel.WorkQueues("critical")
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := q.Run(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if ran["critical"] != 1 || ran["default"] != 0 {
		t.Fatalf("ran = %v, want only critical", ran)
	}
}
