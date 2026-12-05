// Package quivertest is the contract suite every quiver.Driver must pass,
// and a virtual clock for deterministic job tests.
package quivertest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private|dsn`)

// Start is where every VirtualClock of the suite starts.
var Start = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// VirtualClock is a goroutine-safe clock that only moves when told to.
type VirtualClock struct {
	mu sync.Mutex
	t  time.Time
}

// NewVirtualClock returns a clock at t.
func NewVirtualClock(t time.Time) *VirtualClock { return &VirtualClock{t: t} }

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

// Factory returns a fresh, empty driver that uses clock wherever it must
// read the time itself.
type Factory func(t *testing.T, clock func() time.Time) quiver.Driver

// TxFunc begins a transaction that d's EnqueueTx accepts.
type TxFunc func(t *testing.T, d quiver.Driver) (tx any, commit, rollback func() error)

type suite struct {
	newDriver Factory
	begin     TxFunc
	queueOpts func(t *testing.T) []quiver.Option
	jump      time.Duration
	unordered bool
}

// Option configures RunDriverSuite.
type Option func(*suite)

// WithTx runs the transactional enqueue tests with transactions from begin.
func WithTx(begin TxFunc) Option { return func(s *suite) { s.begin = begin } }

// WithQueueOptions adds fn's options to the queues of each subtest, such as
// quiver.WithOutbox or quiver.WithScheduleDriver. Queues of one subtest
// share one call's options.
func WithQueueOptions(fn func(t *testing.T) []quiver.Option) Option {
	return func(s *suite) { s.queueOpts = fn }
}

// WithoutOrdering skips the checks that due jobs run by priority and then
// in enqueue order, for drivers such as standard SQS queues that cannot.
func WithoutOrdering() Option { return func(s *suite) { s.unordered = true } }

type emailJob struct {
	To   string `json:"to"`
	Tags []int  `json:"tags"`
}

func (emailJob) Kind() string { return "email.send" }

type rawKind string

func (k rawKind) Kind() string { return string(k) }

type seqJob struct {
	N int `json:"n"`
}

func (seqJob) Kind() string { return "seq" }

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

type env struct {
	t    *testing.T
	ctx  context.Context
	d    quiver.Driver
	q    quiver.Queue
	clk  *VirtualClock
	opts []quiver.Option
}

func (s *suite) setup(t *testing.T, opts ...quiver.Option) *env {
	t.Helper()

	clk := NewVirtualClock(Start)
	d := s.newDriver(t, clk.Now)
	var shared []quiver.Option
	if s.queueOpts != nil {
		shared = s.queueOpts(t)
	}
	all := append([]quiver.Option{quiver.WithClock(clk.Now), quiver.WithHeartbeat(time.Hour)}, shared...)
	return &env{t: t, ctx: context.Background(), d: d, q: quiver.New(d, append(all, opts...)...), clk: clk, opts: shared}
}

func (e *env) due(want int) {
	e.t.Helper()
	n, err := e.q.RunDue(e.ctx)
	if err != nil {
		e.t.Fatalf("RunDue: %v", err)
	}
	if n != want {
		e.t.Fatalf("RunDue handled %d jobs, want %d", n, want)
	}
}

func (e *env) enqueue(args quiver.JobArgs, opts ...quiver.EnqueueOption) string {
	e.t.Helper()
	ids, err := e.q.EnqueueRaw(e.ctx, item(args, opts...))
	if err != nil {
		e.t.Fatalf("enqueue %s: %v", args.Kind(), err)
	}
	return ids[0]
}

func item(args quiver.JobArgs, opts ...quiver.EnqueueOption) quiver.EnqueueItem {
	return quiver.NewEnqueueItem(args, opts...)
}

// counter handles kind, counting calls, and returns fn(n) for the nth call.
func (e *env) counter(kind string, fn func(n int, j *quiver.RawJob) error) *atomic.Int32 {
	var calls atomic.Int32
	e.q.HandleRaw(kind, func(_ context.Context, j *quiver.RawJob) error {
		n := int(calls.Add(1))
		if j.Attempt < 1 || j.MaxAttempts < 1 || j.ID == "" {
			return fmt.Errorf("bad job metadata %+v", j)
		}
		if fn != nil {
			return fn(n, j)
		}
		return nil
	})
	return &calls
}

func (e *env) caps() map[string]bool {
	out := map[string]bool{}
	for _, c := range e.q.Describe().Capabilities {
		out[c] = true
	}
	return out
}

// RunDriverSuite runs the driver contract on drivers from newDriver. Each
// subtest gets a fresh driver and a VirtualClock at Start. Subtests of an
// optional capability run when the queue reports it.
func RunDriverSuite(t *testing.T, newDriver Factory, opts ...Option) {
	t.Helper()

	s := &suite{newDriver: newDriver, jump: 2 * time.Hour}
	for _, o := range opts {
		o(s)
	}
	t.Run("Core", s.core)
	t.Run("Unique", s.unique)
	t.Run("Tx", s.tx)
	t.Run("Schedules", s.schedules)
	t.Run("Admin", s.admin)
}

func (s *suite) core(t *testing.T) {
	t.Run("TypedRoundTrip", func(t *testing.T) {
		e := s.setup(t)
		var got *quiver.Job[emailJob]
		quiver.Handle(e.q, func(_ context.Context, j *quiver.Job[emailJob]) error { got = j; return nil })
		id, err := quiver.Enqueue(e.ctx, e.q, emailJob{To: "a@example.com", Tags: []int{1, 2}},
			quiver.Tags("welcome", "signup"), quiver.Meta("tenant", "acme"))
		if err != nil || id == "" {
			t.Fatalf("Enqueue = %q, %v", id, err)
		}
		e.due(1)
		if got == nil || got.Args.To != "a@example.com" || len(got.Args.Tags) != 2 || got.Args.Tags[1] != 2 {
			t.Fatalf("args = %+v", got)
		}
		if got.ID != id || got.Kind != "email.send" || got.Queue != quiver.DefaultQueue || got.Priority != quiver.DefaultPriority ||
			got.Attempt != 1 || got.MaxAttempts != 5 || !got.EnqueuedAt.Equal(Start) || !got.ScheduledAt.Equal(Start) {
			t.Fatalf("job = %+v", got.RawJob)
		}
		if !slices.Equal(got.Tags, []string{"welcome", "signup"}) || got.Meta["tenant"] != "acme" {
			t.Fatalf("tags %v meta %v", got.Tags, got.Meta)
		}
	})

	t.Run("DeliveredOnceAfterSuccess", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("k", nil)
		e.enqueue(rawKind("k"))
		e.due(1)
		e.due(0)
		e.clk.Advance(s.jump)
		e.due(0)
		if calls.Load() != 1 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("FIFOForJobsDueTogether", func(t *testing.T) {
		if s.unordered {
			t.Skip("driver does not order jobs")
		}
		e := s.setup(t)
		var order []int
		quiver.Handle(e.q, func(_ context.Context, j *quiver.Job[seqJob]) error { order = append(order, j.Args.N); return nil })
		for n := range 4 {
			e.enqueue(seqJob{n})
		}
		e.due(4)
		if fmt.Sprint(order) != "[0 1 2 3]" {
			t.Fatalf("order = %v", order)
		}
	})

	t.Run("PriorityBeforeAge", func(t *testing.T) {
		if s.unordered {
			t.Skip("driver does not order jobs")
		}
		e := s.setup(t)
		var order []int
		quiver.Handle(e.q, func(_ context.Context, j *quiver.Job[seqJob]) error { order = append(order, j.Args.N); return nil })
		e.enqueue(seqJob{4}, quiver.Priority(4))
		e.enqueue(seqJob{2})
		e.enqueue(seqJob{1}, quiver.Priority(1))
		e.enqueue(seqJob{3}, quiver.Priority(3))
		e.due(4)
		if fmt.Sprint(order) != "[1 2 3 4]" {
			t.Fatalf("order = %v", order)
		}
		if _, err := quiver.Enqueue(e.ctx, e.q, seqJob{}, quiver.Priority(5)); err == nil {
			t.Error("priority 5 accepted")
		}
	})

	t.Run("RetryWithBackoff", func(t *testing.T) {
		e := s.setup(t)
		var attempts []int
		calls := e.counter("k", func(n int, j *quiver.RawJob) error {
			attempts = append(attempts, j.Attempt)
			if n < 3 {
				return errors.New("flaky")
			}
			return nil
		})
		e.enqueue(rawKind("k"))
		e.due(1)
		e.due(0)
		e.clk.Advance(s.jump)
		e.due(1)
		e.due(0)
		e.clk.Advance(s.jump)
		e.due(1)
		e.clk.Advance(s.jump)
		e.due(0)
		if calls.Load() != 3 || fmt.Sprint(attempts) != "[1 2 3]" {
			t.Fatalf("calls = %d attempts = %v", calls.Load(), attempts)
		}
	})

	t.Run("MaxAttemptsThenBuried", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("k", func(int, *quiver.RawJob) error { return errors.New("always") })
		e.enqueue(rawKind("k"), quiver.MaxAttempts(2))
		for range 5 {
			want := 0
			if calls.Load() < 2 {
				want = 1
			}
			e.due(want)
			e.clk.Advance(s.jump)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})

	t.Run("DiscardBuriesAtOnce", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("k", func(int, *quiver.RawJob) error { return quiver.Discard(errors.New("bad input")) })
		e.enqueue(rawKind("k"), quiver.MaxAttempts(10))
		e.due(1)
		e.clk.Advance(s.jump)
		e.due(0)
		if calls.Load() != 1 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("SnoozeKeepsAttempt", func(t *testing.T) {
		e := s.setup(t)
		var attempts []int
		e.counter("k", func(n int, j *quiver.RawJob) error {
			attempts = append(attempts, j.Attempt)
			if n < 3 {
				return quiver.Snooze(10 * time.Minute)
			}
			return nil
		})
		e.enqueue(rawKind("k"), quiver.MaxAttempts(1))
		e.due(1)
		e.clk.Advance(9 * time.Minute)
		e.due(0)
		e.clk.Advance(time.Minute)
		e.due(1)
		e.clk.Advance(10 * time.Minute)
		e.due(1)
		e.clk.Advance(s.jump)
		e.due(0)
		if fmt.Sprint(attempts) != "[1 1 1]" {
			t.Fatalf("attempts = %v, want snoozes not to count", attempts)
		}
	})

	t.Run("PanicIsAFailure", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("k", func(n int, _ *quiver.RawJob) error {
			if n == 1 {
				panic("boom")
			}
			return nil
		})
		e.enqueue(rawKind("k"))
		e.due(1)
		e.clk.Advance(s.jump)
		e.due(1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("RedeliveryAfterVisibilityTimeout", func(t *testing.T) {
		e := s.setup(t)
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		e.q.HandleRaw("slow", func(context.Context, *quiver.RawJob) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil
		})
		e.enqueue(rawKind("slow"))
		first := make(chan error, 1)
		go func() { _, err := e.q.RunDue(e.ctx); first <- err }()
		wait(t, started, "first delivery")
		e.due(0)
		e.clk.Advance(s.jump)
		e.due(1)
		close(release)
		if err := wait(t, first, "first worker"); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(s.jump)
		e.due(0)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want one redelivery", calls.Load())
		}
	})

	t.Run("StaleLeaseIsIgnored", func(t *testing.T) {
		e := s.setup(t)
		e.enqueue(rawKind("k"))
		claim := func() *quiver.RawJob {
			now := e.clk.Now()
			j, err := e.d.Claim(e.ctx, quiver.ClaimRequest{Kinds: []string{"k"}, Now: now, LeaseUntil: now.Add(time.Minute)})
			if err != nil {
				t.Fatal(err)
			}
			return j
		}
		first := claim()
		if first == nil || first.Lease == "" {
			t.Fatalf("claim = %+v", first)
		}
		e.clk.Advance(2 * time.Minute)
		second := claim()
		if second == nil || second.ID != first.ID || second.Lease == first.Lease || second.Attempt != 2 {
			t.Fatalf("second claim = %+v", second)
		}
		if err := e.d.Retry(e.ctx, first, e.clk.Now(), "stale"); err != nil {
			t.Fatal(err)
		}
		if j := claim(); j != nil {
			t.Fatalf("a stale retry released the live delivery: %+v", j)
		}
		if err := e.d.Ack(e.ctx, first, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		if err := e.d.Retry(e.ctx, second, e.clk.Now(), "live"); err != nil {
			t.Fatal(err)
		}
		third := claim()
		if third == nil || third.Attempt != 3 {
			t.Fatalf("a stale ack completed the live delivery: third claim = %+v", third)
		}
		if err := e.d.Ack(e.ctx, third, e.clk.Now()); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(s.jump)
		if j := claim(); j != nil {
			t.Fatalf("acked job claimed again: %+v", j)
		}
	})

	t.Run("HeartbeatKeepsLongJobLeased", func(t *testing.T) {
		e := s.setup(t, quiver.WithVisibilityTimeout(time.Minute), quiver.WithHeartbeat(5*time.Millisecond))
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		e.q.HandleRaw("long", func(context.Context, *quiver.RawJob) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
			return nil
		})
		e.enqueue(rawKind("long"))
		first := make(chan error, 1)
		go func() { _, err := e.q.RunDue(e.ctx); first <- err }()
		wait(t, started, "delivery")
		for range 3 {
			e.clk.Advance(50 * time.Second)
			time.Sleep(100 * time.Millisecond)
			e.due(0)
		}
		close(release)
		if err := wait(t, first, "worker"); err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d: the lease ran out while the job ran", calls.Load())
		}
	})

	t.Run("ScheduledAtAndIn", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("k", nil)
		e.enqueue(rawKind("k"), quiver.In(10*time.Minute))
		e.enqueue(rawKind("k"), quiver.At(Start.Add(time.Hour)))
		e.due(0)
		e.clk.Advance(9 * time.Minute)
		e.due(0)
		e.clk.Advance(time.Minute)
		e.due(1)
		e.clk.Advance(49 * time.Minute)
		e.due(0)
		e.clk.Advance(time.Minute)
		e.due(1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("ClaimHonoursQueues", func(t *testing.T) {
		e := s.setup(t)
		e.enqueue(rawKind("k"), quiver.OnQueue("bulk"))
		e.enqueue(rawKind("k"), quiver.OnQueue("mail"))
		now := e.clk.Now()
		req := quiver.ClaimRequest{Queues: []string{"mail"}, Kinds: []string{"k"}, Now: now, LeaseUntil: now.Add(time.Minute)}
		j, err := e.d.Claim(e.ctx, req)
		if err != nil || j == nil || j.Queue != "mail" {
			t.Fatalf("claim = %+v, %v", j, err)
		}
		if j, err := e.d.Claim(e.ctx, req); err != nil || j != nil {
			t.Fatalf("second mail claim = %+v, %v", j, err)
		}
	})

	t.Run("LanesDoNotStarveEachOther", func(t *testing.T) {
		e := s.setup(t, quiver.WithPollInterval(5*time.Millisecond),
			quiver.Queues(quiver.QueueConfig{Name: "bulk", Concurrency: 1}, quiver.QueueConfig{Name: "critical", Concurrency: 1}))
		release := make(chan struct{})
		bulkStarted := make(chan struct{}, 1)
		critical := make(chan string, 1)
		e.q.HandleRaw("work", func(_ context.Context, j *quiver.RawJob) error {
			if j.Queue == "bulk" {
				bulkStarted <- struct{}{}
				<-release
				return nil
			}
			critical <- j.Queue
			return nil
		})
		e.enqueue(rawKind("work"), quiver.OnQueue("bulk"))
		e.enqueue(rawKind("work"), quiver.OnQueue("bulk"))
		runCtx, cancel := context.WithCancel(e.ctx)
		ran := make(chan error, 1)
		go func() { ran <- e.q.Run(runCtx) }()
		wait(t, bulkStarted, "bulk job")
		e.enqueue(rawKind("work"), quiver.OnQueue("critical"))
		if q := wait(t, critical, "critical job while bulk is busy"); q != "critical" {
			t.Fatalf("queue = %q", q)
		}
		close(release)
		cancel()
		if err := wait(t, ran, "Run"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("UnhandledKindWaitsForHandler", func(t *testing.T) {
		e := s.setup(t)
		other := e.counter("other", nil)
		e.enqueue(rawKind("late"))
		e.due(0)
		late := e.counter("late", nil)
		e.clk.Advance(time.Minute)
		e.due(1)
		if late.Load() != 1 || other.Load() != 0 {
			t.Fatalf("late=%d other=%d", late.Load(), other.Load())
		}
	})

	t.Run("TimeoutCancelsHandler", func(t *testing.T) {
		e := s.setup(t)
		errs := make(chan error, 1)
		e.counter("k", func(n int, _ *quiver.RawJob) error { return nil })
		e.q.HandleRaw("slow", func(ctx context.Context, _ *quiver.RawJob) error {
			<-ctx.Done()
			errs <- ctx.Err()
			return ctx.Err()
		})
		e.enqueue(rawKind("slow"), quiver.Timeout(20*time.Millisecond), quiver.MaxAttempts(1))
		e.due(1)
		if err := wait(t, errs, "timeout"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("handler ctx err = %v", err)
		}
	})

	t.Run("EnqueueManyKeepsOrder", func(t *testing.T) {
		e := s.setup(t)
		var mu sync.Mutex
		var seen []int
		quiver.Handle(e.q, func(_ context.Context, j *quiver.Job[seqJob]) error {
			mu.Lock()
			seen = append(seen, j.Args.N)
			mu.Unlock()
			return nil
		})
		var items []quiver.EnqueueItem
		for n := range 25 {
			items = append(items, quiver.NewEnqueueItem(seqJob{n}))
		}
		ids, err := quiver.EnqueueMany(e.ctx, e.q, items...)
		if err != nil || len(ids) != 25 {
			t.Fatalf("EnqueueMany = %d ids, %v", len(ids), err)
		}
		if len(uniq(ids)) != 25 {
			t.Fatal("duplicate ids")
		}
		e.due(25)
		if len(seen) != 25 || len(uniqInts(seen)) != 25 {
			t.Fatalf("seen = %v", seen)
		}
		for i, n := range seen {
			if n != i && !s.unordered {
				t.Fatalf("order = %v", seen)
			}
		}
	})

	t.Run("ConcurrentEnqueue", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("k", nil)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for range 5 {
					if _, err := quiver.Enqueue(e.ctx, e.q, rawKind("k")); err != nil {
						t.Error(err)
					}
				}
			})
		}
		wg.Wait()
		e.due(40)
		if calls.Load() != 40 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})

	t.Run("CanceledContext", func(t *testing.T) {
		e := s.setup(t)
		c, cancel := context.WithCancel(e.ctx)
		cancel()
		if _, err := quiver.Enqueue(c, e.q, rawKind("k")); err == nil {
			t.Error("Enqueue on canceled context succeeded")
		}
		if _, err := e.q.RunDue(c); err == nil {
			t.Error("RunDue on canceled context succeeded")
		}
	})

	t.Run("RunDeliversAndShutsDownGracefully", func(t *testing.T) {
		e := s.setup(t, quiver.WithPollInterval(5*time.Millisecond))
		started := make(chan struct{})
		release := make(chan struct{})
		finished := make(chan error, 1)
		e.q.HandleRaw("k", func(hctx context.Context, _ *quiver.RawJob) error {
			close(started)
			<-release
			finished <- hctx.Err()
			return nil
		})
		e.enqueue(rawKind("k"))
		runCtx, cancel := context.WithCancel(e.ctx)
		defer cancel()
		ran := make(chan error, 1)
		go func() { ran <- e.q.Run(runCtx) }()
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
		e.due(0)
	})

	t.Run("DescribeRedaction", func(t *testing.T) {
		e := s.setup(t)
		d := e.q.Describe()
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

func uniqInts(s []int) map[int]bool {
	out := map[int]bool{}
	for _, v := range s {
		out[v] = true
	}
	return out
}

func uniq(s []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range s {
		out[v] = true
	}
	return out
}

func (s *suite) unique(t *testing.T) {
	e := s.setup(t)
	if !e.caps()["unique"] {
		if _, err := quiver.Enqueue(e.ctx, e.q, rawKind("k"), quiver.Unique("x")); !errors.Is(err, quiver.ErrNoUnique) {
			t.Fatalf("Unique on a driver without it = %v, want ErrNoUnique", err)
		}
		t.Skip("driver does not report the unique capability")
	}
	t.Run("SkipsWhileLive", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("charge", nil)
		a := e.enqueue(rawKind("charge"), quiver.Unique("order-1"))
		b := e.enqueue(rawKind("charge"), quiver.Unique("order-1"))
		c := e.enqueue(rawKind("charge"), quiver.Unique("order-2"))
		if a != b || a == c {
			t.Fatalf("ids %s %s %s", a, b, c)
		}
		e.due(2)
		d := e.enqueue(rawKind("charge"), quiver.Unique("order-1"))
		if d == a {
			t.Fatal("key still held after the job completed")
		}
		e.due(1)
		if calls.Load() != 3 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
	t.Run("UniqueForHoldsAfterCompletion", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("digest", nil)
		a := e.enqueue(rawKind("digest"), quiver.Unique("daily", quiver.UniqueFor(time.Hour)))
		e.due(1)
		e.clk.Advance(30 * time.Minute)
		if b := e.enqueue(rawKind("digest"), quiver.Unique("daily", quiver.UniqueFor(time.Hour))); b != a {
			t.Fatal("window did not hold the key after completion")
		}
		e.due(0)
		e.clk.Advance(31 * time.Minute)
		if c := e.enqueue(rawKind("digest"), quiver.Unique("daily", quiver.UniqueFor(time.Hour))); c == a {
			t.Fatal("key held past its window")
		}
		e.due(1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
	t.Run("UniqueForCountsFromCompletion", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("digest", nil)
		opt := quiver.Unique("late", quiver.UniqueFor(time.Hour))
		a := e.enqueue(rawKind("digest"), quiver.In(2*time.Hour), opt)
		e.clk.Advance(2 * time.Hour)
		e.due(1)
		if b := e.enqueue(rawKind("digest"), opt); b != a {
			t.Fatal("key released at completion; UniqueFor must count from completion, not enqueue")
		}
		e.clk.Advance(59 * time.Minute)
		if b := e.enqueue(rawKind("digest"), opt); b != a {
			t.Fatal("key released before UniqueFor elapsed after completion")
		}
		e.clk.Advance(time.Minute + time.Second)
		if c := e.enqueue(rawKind("digest"), opt); c == a {
			t.Fatal("key held past UniqueFor after completion")
		}
		e.due(1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
	t.Run("FromJobDefaults", func(t *testing.T) {
		e := s.setup(t)
		got := make(chan *quiver.Job[invoiceJob], 2)
		quiver.Handle(e.q, func(_ context.Context, j *quiver.Job[invoiceJob]) error { got <- j; return nil })
		x := e.enqueue(invoiceJob{ID: "7"})
		if y := e.enqueue(invoiceJob{ID: "7"}); x != y {
			t.Fatalf("defaults key not applied: %s %s", x, y)
		}
		if z := e.enqueue(invoiceJob{ID: "8"}, quiver.OnQueue("other")); z == x {
			t.Fatal("different key deduplicated")
		}
		e.due(2)
		for range 2 {
			j := wait(t, got, "invoice")
			want := "billing"
			if j.Args.ID == "8" {
				want = "other"
			}
			if j.Queue != want || j.Priority != 1 || j.MaxAttempts != 3 || j.UniqueKey != "invoice:"+j.Args.ID {
				t.Fatalf("job = %+v", j.RawJob)
			}
		}
	})
}

type invoiceJob struct {
	ID string `json:"id"`
}

func (invoiceJob) Kind() string { return "invoice" }

func (j invoiceJob) Defaults() quiver.JobDefaults {
	return quiver.JobDefaults{Queue: "billing", Priority: 1, MaxAttempts: 3, UniqueKey: "invoice:" + j.ID}
}

func (s *suite) tx(t *testing.T) {
	if s.begin == nil {
		e := s.setup(t)
		if !e.caps()["tx"] {
			if _, err := quiver.EnqueueTx(e.ctx, e.q, struct{}{}, rawKind("k")); !errors.Is(err, quiver.ErrNoTx) {
				t.Fatalf("EnqueueTx without tx support = %v, want ErrNoTx", err)
			}
		}
		t.Skip("no transaction factory; pass quivertest.WithTx")
	}
	t.Run("CommitAndRollback", func(t *testing.T) {
		e := s.setup(t)
		calls := e.counter("k", nil)
		tx, _, rollback := s.begin(t, e.d)
		if _, err := quiver.EnqueueTx(e.ctx, e.q, tx, rawKind("k")); err != nil {
			t.Fatal(err)
		}
		if err := rollback(); err != nil {
			t.Fatal(err)
		}
		e.due(0)
		tx, commit, _ := s.begin(t, e.d)
		id, err := quiver.EnqueueTx(e.ctx, e.q, tx, rawKind("k"))
		if err != nil || id == "" {
			t.Fatal(id, err)
		}
		if m, ok := e.q.(quiver.Manager); ok && e.caps()["admin"] {
			if jobs, err := m.Jobs(e.ctx, quiver.JobFilter{Kind: "k"}); err != nil || len(jobs) != 0 {
				t.Fatalf("job visible before commit: %d, %v", len(jobs), err)
			}
		}
		if err := commit(); err != nil {
			t.Fatal(err)
		}
		e.due(1)
		if calls.Load() != 1 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
	t.Run("UnknownTxType", func(t *testing.T) {
		e := s.setup(t)
		if _, err := quiver.EnqueueTx(e.ctx, e.q, struct{}{}, rawKind("k")); !errors.Is(err, quiver.ErrNoTx) {
			t.Fatalf("err = %v, want ErrNoTx", err)
		}
	})
}

type reportJob struct {
	Day string `json:"day"`
}

func (reportJob) Kind() string { return "report" }

func (s *suite) schedules(t *testing.T) {
	e := s.setup(t)
	if !e.caps()["schedule"] {
		if err := quiver.Every(e.q, "x", quiver.Interval(time.Minute), func(context.Context) error { return nil }); !errors.Is(err, quiver.ErrNoPeriodic) {
			t.Fatalf("Every without schedules = %v", err)
		}
		t.Skip("driver does not report the schedule capability")
	}
	t.Run("EveryAndCron", func(t *testing.T) {
		e := s.setup(t)
		var interval, cron atomic.Int32
		if err := quiver.Every(e.q, "tick", quiver.Interval(time.Minute), func(context.Context) error { interval.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		spec, err := quiver.Cron("*/5 * * * *")
		if err != nil {
			t.Fatal(err)
		}
		if err := quiver.Every(e.q, "cron", spec, func(context.Context) error { cron.Add(1); return nil }); err != nil {
			t.Fatal(err)
		}
		e.due(0)
		e.clk.Advance(59 * time.Second)
		e.due(0)
		e.clk.Advance(time.Second)
		e.due(1)
		e.clk.Advance(4 * time.Minute)
		e.due(2)
		if interval.Load() != 2 || cron.Load() != 1 {
			t.Fatalf("interval=%d cron=%d", interval.Load(), cron.Load())
		}
		e.clk.Advance(3 * time.Hour)
		e.due(2)
		e.due(0)
		if interval.Load() != 3 || cron.Load() != 2 {
			t.Fatalf("missed runs were replayed: interval=%d cron=%d", interval.Load(), cron.Load())
		}
	})
	t.Run("TypedScheduleEnqueuesRealJobs", func(t *testing.T) {
		e := s.setup(t)
		got := make(chan *quiver.Job[reportJob], 4)
		var fail atomic.Bool
		fail.Store(true)
		quiver.Handle(e.q, func(_ context.Context, j *quiver.Job[reportJob]) error {
			got <- j
			if fail.Swap(false) {
				return errors.New("first run fails")
			}
			return nil
		})
		n := 0
		err := quiver.Schedule(e.q, "daily-report", quiver.Interval(time.Hour), func() reportJob {
			n++
			return reportJob{Day: fmt.Sprint(n)}
		}, quiver.OnQueue("reports"))
		if err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(time.Hour)
		e.due(1)
		j := wait(t, got, "scheduled job")
		if j.Args.Day != "1" || j.Queue != "reports" || j.Schedule() != "daily-report" {
			t.Fatalf("job = %+v", j)
		}
		e.clk.Advance(30 * time.Minute)
		e.due(1)
		if j := wait(t, got, "retry"); j.Attempt != 2 || j.Args.Day != "1" {
			t.Fatalf("retry = %+v", j)
		}
		m := e.q.(quiver.Manager)
		if err := m.RunScheduleNow(e.ctx, "daily-report"); err != nil {
			t.Fatal(err)
		}
		e.due(1)
		if j := wait(t, got, "run now"); j.Args.Day != "2" {
			t.Fatalf("run now = %+v", j)
		}
		if err := m.RunScheduleNow(e.ctx, "nope"); !errors.Is(err, quiver.ErrUnknownSchedule) {
			t.Fatalf("unknown schedule = %v", err)
		}
		states, err := m.ScheduleStates(e.ctx)
		if err != nil || len(states) != 1 || states[0].Kind != "report" || !states[0].Next.Equal(Start.Add(2*time.Hour)) {
			t.Fatalf("states = %+v, %v", states, err)
		}
	})
	t.Run("FailureDoesNotBreakSchedule", func(t *testing.T) {
		e := s.setup(t)
		var calls atomic.Int32
		_ = quiver.Every(e.q, "bad", quiver.Interval(time.Minute), func(context.Context) error {
			if calls.Add(1) == 1 {
				return errors.New("fail once")
			}
			return nil
		})
		e.due(0)
		e.clk.Advance(time.Minute)
		e.due(1)
		e.clk.Advance(time.Minute)
		e.due(1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
	t.Run("RejectsBadInput", func(t *testing.T) {
		e := s.setup(t)
		fn := func(context.Context) error { return nil }
		if err := quiver.Every(e.q, "x", quiver.Interval(0), fn); err == nil {
			t.Error("zero interval accepted")
		}
		if err := quiver.Every(e.q, "", quiver.Interval(time.Second), fn); err == nil {
			t.Error("empty name accepted")
		}
	})
	t.Run("OneWinnerAcrossWorkers", func(t *testing.T) {
		e := s.setup(t)
		other := quiver.New(e.d, append([]quiver.Option{quiver.WithClock(e.clk.Now)}, e.opts...)...)
		var calls atomic.Int32
		for _, q := range []quiver.Queue{e.q, other} {
			if err := quiver.Every(q, "shared", quiver.Interval(time.Minute), func(context.Context) error { calls.Add(1); return nil }); err != nil {
				t.Fatal(err)
			}
		}
		e.due(0)
		if _, err := other.RunDue(e.ctx); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(time.Minute)
		var wg sync.WaitGroup
		for _, q := range []quiver.Queue{e.q, other} {
			wg.Go(func() {
				if _, err := q.RunDue(e.ctx); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		if calls.Load() != 1 {
			t.Fatalf("occurrence ran %d times", calls.Load())
		}
	})
}

func (s *suite) admin(t *testing.T) {
	e := s.setup(t)
	if !e.caps()["admin"] {
		if _, err := e.q.(quiver.Manager).Jobs(e.ctx, quiver.JobFilter{}); !errors.Is(err, quiver.ErrNotManaged) {
			t.Fatalf("Jobs without admin = %v", err)
		}
		t.Skip("driver does not report the admin capability")
	}
	t.Run("ListGetAndStates", func(t *testing.T) {
		e := s.setup(t)
		m := e.q.(quiver.Manager)
		e.counter("ok", nil)
		e.counter("bad", func(int, *quiver.RawJob) error { return errors.New("nope") })
		okID := e.enqueue(rawKind("ok"), quiver.Tags("t1"))
		badID := e.enqueue(rawKind("bad"), quiver.MaxAttempts(1), quiver.OnQueue("other"))
		laterID := e.enqueue(rawKind("ok"), quiver.In(time.Hour))
		e.clk.Advance(time.Second)
		e.due(2)
		j, err := m.Job(e.ctx, okID)
		if err != nil || j.State != quiver.JobCompleted || !j.CompletedAt.Equal(Start.Add(time.Second)) || j.Tags[0] != "t1" {
			t.Fatalf("ok job = %+v, %v", j, err)
		}
		j, err = m.Job(e.ctx, badID)
		if err != nil || j.State != quiver.JobFailed || j.Error != "nope" || j.Queue != "other" {
			t.Fatalf("bad job = %+v, %v", j, err)
		}
		if _, err := m.Job(e.ctx, "missing"); !errors.Is(err, quiver.ErrJobNotFound) {
			t.Fatalf("missing = %v", err)
		}
		all, err := m.Jobs(e.ctx, quiver.JobFilter{})
		if err != nil || len(all) != 3 || all[0].ID != laterID {
			t.Fatalf("jobs = %d, %v (want newest first)", len(all), err)
		}
		var payload any
		if json.Unmarshal(all[0].Payload, &payload) != nil {
			t.Fatalf("payload %q is not JSON", all[0].Payload)
		}
		pending, _ := m.Jobs(e.ctx, quiver.JobFilter{State: quiver.JobPending})
		if len(pending) != 1 || pending[0].ID != laterID {
			t.Fatalf("pending = %+v", pending)
		}
		limited, _ := m.Jobs(e.ctx, quiver.JobFilter{Limit: 1, Kind: "ok"})
		if len(limited) != 1 || limited[0].Kind != "ok" {
			t.Fatalf("limited = %+v", limited)
		}
		counts, err := m.JobCounts(e.ctx)
		if err != nil || counts[quiver.JobPending] != 1 || counts[quiver.JobCompleted] != 1 || counts[quiver.JobFailed] != 1 {
			t.Fatalf("counts = %v, %v", counts, err)
		}
	})
	t.Run("RetryCancelDeletePurge", func(t *testing.T) {
		e := s.setup(t)
		m := e.q.(quiver.Manager)
		var fail atomic.Bool
		fail.Store(true)
		calls := e.counter("k", func(int, *quiver.RawJob) error {
			if fail.Load() {
				return errors.New("down")
			}
			return nil
		})
		id := e.enqueue(rawKind("k"), quiver.MaxAttempts(1))
		e.due(1)
		if err := m.Retry(e.ctx, "missing"); !errors.Is(err, quiver.ErrJobNotFound) {
			t.Fatalf("retry missing = %v", err)
		}
		fail.Store(false)
		if err := m.Retry(e.ctx, id); err != nil {
			t.Fatal(err)
		}
		e.due(1)
		if j, _ := m.Job(e.ctx, id); j.State != quiver.JobCompleted || j.Attempt != 1 {
			t.Fatalf("retried job = %+v", j)
		}
		if err := m.Retry(e.ctx, id); !errors.Is(err, quiver.ErrJobNotFound) {
			t.Fatalf("retry completed = %v", err)
		}
		cancelID := e.enqueue(rawKind("k"), quiver.In(time.Minute))
		if err := m.Cancel(e.ctx, cancelID); err != nil {
			t.Fatal(err)
		}
		e.clk.Advance(time.Hour)
		e.due(0)
		if j, _ := m.Job(e.ctx, cancelID); j.State != quiver.JobCancelled {
			t.Fatalf("cancelled job = %+v", j)
		}
		if err := m.Delete(e.ctx, cancelID); err != nil {
			t.Fatal(err)
		}
		if err := m.Delete(e.ctx, cancelID); !errors.Is(err, quiver.ErrJobNotFound) {
			t.Fatalf("delete twice = %v", err)
		}
		e.enqueue(rawKind("k"), quiver.In(time.Hour))
		e.enqueue(rawKind("k"), quiver.In(time.Hour), quiver.OnQueue("other"))
		if _, err := m.Purge(e.ctx, quiver.JobFilter{State: quiver.JobRunning}); err == nil {
			t.Error("purging running jobs allowed")
		}
		n, err := m.Purge(e.ctx, quiver.JobFilter{State: quiver.JobPending, Queue: "other"})
		if err != nil || n != 1 {
			t.Fatalf("purge = %d, %v", n, err)
		}
		n, err = m.Purge(e.ctx, quiver.JobFilter{})
		if err != nil || n != 2 {
			t.Fatalf("purge all = %d, %v", n, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
	t.Run("PauseAndResume", func(t *testing.T) {
		e := s.setup(t)
		m := e.q.(quiver.Manager)
		calls := e.counter("k", nil)
		e.enqueue(rawKind("k"), quiver.OnQueue("mail"))
		e.enqueue(rawKind("k"))
		if err := m.PauseQueue(e.ctx, "mail"); err != nil {
			t.Fatal(err)
		}
		e.due(1)
		stats, err := m.QueueStats(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		var mail *quiver.QueueStats
		for i := range stats {
			if stats[i].Name == "mail" {
				mail = &stats[i]
			}
		}
		if mail == nil || !mail.Paused || mail.Counts[quiver.JobPending] != 1 {
			t.Fatalf("stats = %+v", stats)
		}
		if err := m.ResumeQueue(e.ctx, "mail"); err != nil {
			t.Fatal(err)
		}
		e.due(1)
		if calls.Load() != 2 {
			t.Fatalf("calls = %d", calls.Load())
		}
	})
	t.Run("RetentionPrunesFinishedJobs", func(t *testing.T) {
		e := s.setup(t, quiver.WithRetention(time.Hour))
		m := e.q.(quiver.Manager)
		e.counter("k", nil)
		done := e.enqueue(rawKind("k"))
		e.due(1)
		later := e.enqueue(rawKind("k"), quiver.In(3*time.Hour))
		e.clk.Advance(59 * time.Minute)
		e.due(0)
		if _, err := m.Job(e.ctx, done); err != nil {
			t.Fatalf("pruned before retention ended: %v", err)
		}
		e.clk.Advance(2 * time.Minute)
		e.due(0)
		if _, err := m.Job(e.ctx, done); !errors.Is(err, quiver.ErrJobNotFound) {
			t.Fatalf("finished job kept past retention: %v", err)
		}
		if _, err := m.Job(e.ctx, later); err != nil {
			t.Fatalf("pending job pruned: %v", err)
		}
	})
	t.Run("CancelledRunningJobIgnoresOutcome", func(t *testing.T) {
		e := s.setup(t)
		m := e.q.(quiver.Manager)
		started := make(chan struct{})
		release := make(chan struct{})
		e.q.HandleRaw("k", func(context.Context, *quiver.RawJob) error {
			close(started)
			<-release
			return nil
		})
		id := e.enqueue(rawKind("k"))
		done := make(chan error, 1)
		go func() { _, err := e.q.RunDue(e.ctx); done <- err }()
		wait(t, started, "delivery")
		if err := m.Cancel(e.ctx, id); err != nil {
			t.Fatal(err)
		}
		close(release)
		if err := wait(t, done, "worker"); err != nil {
			t.Fatal(err)
		}
		if j, _ := m.Job(e.ctx, id); j.State != quiver.JobCancelled {
			t.Fatalf("state = %s, want cancelled", j.State)
		}
	})
}
