package sqs_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
	"github.com/fletchhq/fletch/quiver/sqs"
	_ "modernc.org/sqlite"
)

var suiteQueues = []string{"default", "bulk", "mail", "critical", "other", "reports", "billing"}

func newDriver(t *testing.T, f *fakeSQS, names []string, opts ...sqs.Option) *sqs.Driver {
	t.Helper()

	urls := map[string]string{}
	for _, n := range names {
		urls[strings.TrimSuffix(n, ".fifo")] = f.url(n)
	}
	d, err := sqs.New(f.client(), urls, append([]sqs.Option{sqs.WithClock(f.clock), sqs.WithWaitTime(0)}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func openSQLite(t *testing.T) *sql.DB {
	t.Helper()

	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "outbox.db")+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// TestDriverContract runs the contract on standard queues, paired with an
// in-memory schedule store and a SQLite outbox for transactions.
func TestDriverContract(t *testing.T) {
	db := openSQLite(t)
	quivertest.RunDriverSuite(t, func(t *testing.T, clock func() time.Time) quiver.Driver {
		t.Helper()

		return newDriver(t, newFakeSQS(t, clock, suiteQueues...), suiteQueues)
	},
		quivertest.WithoutOrdering(),
		quivertest.WithQueueOptions(func(*testing.T) []quiver.Option {
			return []quiver.Option{quiver.WithScheduleDriver(quiver.NewMemoryDriver()), quiver.WithOutbox(db)}
		}),
		quivertest.WithTx(func(t *testing.T, _ quiver.Driver) (any, func() error, func() error) {
			t.Helper()

			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			return tx, tx.Commit, tx.Rollback
		}))
}

type pingJob struct {
	N int `json:"n"`
}

func (pingJob) Kind() string { return "ping" }

func setup(t *testing.T, names []string, opts ...sqs.Option) (*fakeSQS, quiver.Queue, *quivertest.VirtualClock) {
	t.Helper()

	clk := quivertest.NewVirtualClock(quivertest.Start)
	f := newFakeSQS(t, clk.Now, append(names, "dead")...)
	return f, quiver.New(newDriver(t, f, names, opts...), quiver.WithClock(clk.Now)), clk
}

func TestEnqueueManySendsBatchesOfTen(t *testing.T) {
	ctx := t.Context()
	f, q, _ := setup(t, []string{"default"})
	var items []quiver.EnqueueItem
	for i := range 25 {
		items = append(items, quiver.NewEnqueueItem(pingJob{i}))
	}
	ids, err := quiver.EnqueueMany(ctx, q, items...)
	if err != nil || len(ids) != 25 {
		t.Fatal(len(ids), err)
	}
	if n := f.count("SendMessageBatch"); n != 3 {
		t.Fatalf("SendMessageBatch calls = %d, want 3", n)
	}
	var body quiver.RawJob
	if err := json.Unmarshal([]byte(f.bodies("default")[0]), &body); err != nil || body.ID != ids[0] || body.Kind != "ping" {
		t.Fatalf("message body = %+v, %v", body, err)
	}
}

func TestLongDelayIsDeferredWithoutUsingAttempts(t *testing.T) {
	ctx := t.Context()
	_, q, clk := setup(t, []string{"default"})
	var attempts []int
	quiver.Handle(q, func(_ context.Context, j *quiver.Job[pingJob]) error {
		attempts = append(attempts, j.Attempt)
		return nil
	})
	if _, err := quiver.Enqueue(ctx, q, pingJob{}, quiver.In(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for range 8 {
		clk.Advance(15 * time.Minute)
		if _, err := q.RunDue(ctx); err != nil {
			t.Fatal(err)
		}
		if len(attempts) > 0 && clk.Now().Before(quivertest.Start.Add(2*time.Hour)) {
			t.Fatalf("delivered early at %v", clk.Now())
		}
	}
	if len(attempts) != 1 || attempts[0] != 1 {
		t.Fatalf("attempts = %v, want one delivery at attempt 1", attempts)
	}
}

func TestDiscardGoesToDeadLetterQueue(t *testing.T) {
	ctx := t.Context()
	f, _, _ := setup(t, []string{"default"})
	clk := quivertest.NewVirtualClock(quivertest.Start)
	f.clock = clk.Now
	q := quiver.New(newDriver(t, f, []string{"default"}, sqs.WithDeadLetter(f.url("dead"))), quiver.WithClock(clk.Now))
	q.HandleRaw("ping", func(context.Context, *quiver.RawJob) error { return quiver.Discard(errors.New("bad card")) })
	id, err := quiver.Enqueue(ctx, q, pingJob{7})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if left := f.bodies("default"); len(left) != 0 {
		t.Fatalf("source queue kept %d messages", len(left))
	}
	dead := f.bodies("dead")
	var j quiver.RawJob
	if len(dead) != 1 || json.Unmarshal([]byte(dead[0]), &j) != nil || j.ID != id || j.State != quiver.JobFailed || j.Error != "bad card" {
		t.Fatalf("dead letters = %v", dead)
	}
}

func TestRetryBeyondTwelveHoursIsCapped(t *testing.T) {
	ctx := t.Context()
	_, q, clk := setup(t, []string{"default"})
	calls := 0
	q.HandleRaw("ping", func(context.Context, *quiver.RawJob) error {
		calls++
		if calls == 1 {
			return errors.New("later")
		}
		return nil
	})
	if err := quiver.Backoff[pingJob](q, func(int) time.Duration { return 48 * time.Hour }); err != nil {
		t.Fatal(err)
	}
	_, _ = quiver.Enqueue(ctx, q, pingJob{})
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Advance(12 * time.Hour)
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v; want the retry after the 12h cap", n, err)
	}
}

func TestFIFOUniqueAndSnooze(t *testing.T) {
	ctx := t.Context()
	f, q, clk := setup(t, []string{"default.fifo"})
	if caps := q.Describe().Capabilities; len(caps) != 1 || caps[0] != "unique" {
		t.Fatalf("FIFO capabilities = %v", caps)
	}
	snoozed := false
	var runs []int
	quiver.Handle(q, func(_ context.Context, j *quiver.Job[pingJob]) error {
		if j.Args.N == 1 && !snoozed {
			snoozed = true
			return quiver.Snooze(10 * time.Minute)
		}
		runs = append(runs, j.Args.N)
		return nil
	})
	for range 3 {
		if _, err := quiver.Enqueue(ctx, q, pingJob{1}, quiver.Unique("order-1")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := quiver.Enqueue(ctx, q, pingJob{2}); err != nil {
		t.Fatal(err)
	}
	if n := len(f.bodies("default.fifo")); n != 2 {
		t.Fatalf("queue holds %d messages, want the deduplicated 2", n)
	}
	_, _ = q.RunDue(ctx)
	clk.Advance(9 * time.Minute)
	_, _ = q.RunDue(ctx)
	if len(runs) != 1 || runs[0] != 2 {
		t.Fatalf("runs before the snooze ended = %v", runs)
	}
	clk.Advance(time.Minute)
	_, _ = q.RunDue(ctx)
	if len(runs) != 2 || runs[1] != 1 {
		t.Fatalf("runs = %v", runs)
	}
}

func TestStandardQueuesReportNoUnique(t *testing.T) {
	_, q, _ := setup(t, []string{"default"})
	if _, err := quiver.Enqueue(t.Context(), q, pingJob{}, quiver.Unique("x")); !errors.Is(err, quiver.ErrNoUnique) {
		t.Fatalf("err = %v", err)
	}
	if d := q.Describe(); d.Provider != "quiver.sqs" || d.Settings["queues"] != "default" {
		t.Fatalf("describe = %+v", d)
	}
}

func TestLongPollWakesALane(t *testing.T) {
	clk := quivertest.NewVirtualClock(quivertest.Start)
	f := newFakeSQS(t, clk.Now, "default")
	d, err := sqs.New(f.client(), map[string]string{"default": f.url("default")}, sqs.WithClock(clk.Now), sqs.WithWaitTime(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	q := quiver.New(d, quiver.WithClock(clk.Now), quiver.WithConcurrency(1))
	got := make(chan struct{}, 1)
	q.HandleRaw("ping", func(context.Context, *quiver.RawJob) error { got <- struct{}{}; return nil })
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan error, 1)
	go func() { ran <- q.Run(ctx) }()
	time.Sleep(100 * time.Millisecond)
	if _, err := quiver.Enqueue(t.Context(), q, pingJob{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("long-polling lane did not deliver")
	}
	cancel()
	if err := <-ran; err != nil {
		t.Fatal(err)
	}
}

func TestNewValidates(t *testing.T) {
	f := newFakeSQS(t, time.Now, "default")
	if _, err := sqs.New(nil, map[string]string{"default": "u"}); err == nil {
		t.Error("nil API accepted")
	}
	if _, err := sqs.New(f.client(), map[string]string{"mail": "u"}); err == nil {
		t.Error("missing default queue accepted")
	}
	if _, err := sqs.New(f.client(), map[string]string{"default": "u"}, sqs.WithWaitTime(time.Minute)); err == nil {
		t.Error("wait over 20s accepted")
	}
	d, _ := sqs.New(f.client(), map[string]string{"default": f.url("default")})
	q := quiver.New(d)
	if _, err := quiver.Enqueue(t.Context(), q, pingJob{}, quiver.OnQueue("nope")); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Fatalf("unknown queue = %v", err)
	}
}

// TestFIFOSnoozeAttempts checks that a snooze, and the early receive that
// defers the snoozed message on a FIFO queue, do not use an attempt.
func TestFIFOSnoozeAttempts(t *testing.T) {
	ctx := t.Context()
	f, q, clk := setup(t, []string{"default.fifo"})
	var attempts []int
	quiver.Handle(q, func(_ context.Context, j *quiver.Job[pingJob]) error {
		attempts = append(attempts, j.Attempt)
		if j.Args.N == 1 && len(attempts) == 1 {
			return quiver.Snooze(10 * time.Minute)
		}
		return nil
	})
	if _, err := quiver.Enqueue(ctx, q, pingJob{1}, quiver.MaxAttempts(1)); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 0 {
		t.Fatalf("RunDue during the snooze = %d, %v", n, err)
	}
	clk.Advance(10 * time.Minute)
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 1 {
		t.Fatalf("attempts = %v, want [1 1]", attempts)
	}
	if left := f.bodies("default.fifo"); len(left) != 0 {
		t.Fatalf("queue kept %d messages after the job completed", len(left))
	}

	attempts = nil
	if _, err := quiver.Enqueue(ctx, q, pingJob{2}, quiver.MaxAttempts(1), quiver.In(30*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 0 {
		t.Fatalf("RunDue before the delay ended = %d, %v", n, err)
	}
	clk.Advance(30 * time.Minute)
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if len(attempts) != 1 || attempts[0] != 1 {
		t.Fatalf("delayed FIFO attempts = %v, want one delivery at attempt 1", attempts)
	}
}

// TestFIFODelayedPollingGapAttempts checks that a FIFO job deferred once,
// then not polled again until well after the deferral ended, still runs at
// attempts 1 and 2 before it is buried.
func TestFIFODelayedPollingGapAttempts(t *testing.T) {
	ctx := t.Context()
	f, _, _ := setup(t, []string{"default.fifo"})
	clk := quivertest.NewVirtualClock(quivertest.Start)
	f.clock = clk.Now
	q := quiver.New(newDriver(t, f, []string{"default.fifo"}, sqs.WithDeadLetter(f.url("dead"))), quiver.WithClock(clk.Now))
	var attempts []int
	quiver.Handle(q, func(_ context.Context, j *quiver.Job[pingJob]) error {
		attempts = append(attempts, j.Attempt)
		return errors.New("always fails")
	})
	if err := quiver.Backoff[pingJob](q, func(int) time.Duration { return time.Minute }); err != nil {
		t.Fatal(err)
	}
	id, err := quiver.Enqueue(ctx, q, pingJob{}, quiver.In(13*time.Hour), quiver.MaxAttempts(2))
	if err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 0 {
		t.Fatalf("RunDue before the delay ended = %d, %v", n, err)
	}
	clk.Advance(13 * time.Hour)
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue when due = %d, %v", n, err)
	}
	clk.Advance(time.Minute)
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue after the backoff = %d, %v", n, err)
	}
	clk.Advance(13 * time.Hour)
	if n, err := q.RunDue(ctx); err != nil || n != 0 {
		t.Fatalf("RunDue after the job was buried = %d, %v", n, err)
	}
	if len(attempts) != 2 || attempts[0] != 1 || attempts[1] != 2 {
		t.Fatalf("attempts = %v, want [1 2]", attempts)
	}
	if left := f.bodies("default.fifo"); len(left) != 0 {
		t.Fatalf("queue kept %d messages after the job was buried", len(left))
	}
	dead := f.bodies("dead")
	var j quiver.RawJob
	if len(dead) != 1 || json.Unmarshal([]byte(dead[0]), &j) != nil || j.ID != id || j.Attempt != 2 || j.State != quiver.JobFailed {
		t.Fatalf("dead letters = %v", dead)
	}
}
