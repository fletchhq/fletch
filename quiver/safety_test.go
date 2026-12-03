package quiver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type chargeArgs struct {
	Order string `json:"order"`
}

func (chargeArgs) Kind() string { return "charge" }

func TestUniqueKeySkipsWhilePending(t *testing.T) {
	ctx := context.Background()
	q := Memory(WithPollInterval(time.Millisecond))
	var runs atomic.Int32
	Handle(q, func(context.Context, chargeArgs) error { runs.Add(1); return nil })
	for range 3 {
		if err := Enqueue(ctx, q, chargeArgs{"o1"}, UniqueKey("charge:o1")); err != nil {
			t.Fatal(err)
		}
	}
	if err := Enqueue(ctx, q, chargeArgs{"o2"}, UniqueKey("charge:o2")); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 2 {
		t.Fatalf("RunDue = %d, %v; want 2 jobs (one per key)", n, err)
	}
	if err := Enqueue(ctx, q, chargeArgs{"o1"}, UniqueKey("charge:o1")); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.RunDue(ctx); n != 1 {
		t.Fatalf("after the first job succeeded the key is free again; RunDue = %d, want 1", n)
	}
	if runs.Load() != 3 {
		t.Fatalf("runs = %d, want 3", runs.Load())
	}
}

func TestUniqueKeyUnsupportedBackend(t *testing.T) {
	mem := Memory().(*engine).b
	q := NewQueue(struct{ Backend }{mem}, NewConfig(), Description{Provider: "plain"})
	err := Enqueue(context.Background(), q, chargeArgs{"o1"}, UniqueKey("k"))
	if !errors.Is(err, ErrNoUnique) {
		t.Fatalf("err = %v, want ErrNoUnique", err)
	}
}

type txBackend struct {
	Backend
	gotTx any
	gotJ  Job
}

func (b *txBackend) EnqueueTx(_ context.Context, tx any, j Job, _ time.Time) error {
	b.gotTx, b.gotJ = tx, j
	return nil
}

func TestEnqueueTx(t *testing.T) {
	ctx := context.Background()
	if err := EnqueueTx(ctx, Memory(), "tx", chargeArgs{"o1"}); !errors.Is(err, ErrNoTx) {
		t.Fatalf("memory queue: err = %v, want ErrNoTx", err)
	}
	b := &txBackend{Backend: Memory().(*engine).b}
	q := NewQueue(b, NewConfig(), Description{Provider: "tx"})
	tx := &struct{ name string }{"app tx"}
	if err := EnqueueTx(ctx, q, tx, chargeArgs{"o1"}, UniqueKey("charge:o1"), MaxAttempts(2)); err != nil {
		t.Fatal(err)
	}
	if b.gotTx != tx || b.gotJ.Kind != "charge" || b.gotJ.UniqueKey != "charge:o1" || b.gotJ.MaxAttempts != 2 || string(b.gotJ.Payload) != `{"order":"o1"}` {
		t.Fatalf("backend got tx %v job %+v", b.gotTx, b.gotJ)
	}
	if err := EnqueueTx(ctx, q, nil, chargeArgs{"o1"}); !errors.Is(err, ErrNoTx) {
		t.Fatalf("nil tx: err = %v, want ErrNoTx", err)
	}
}

// TestHeartbeatKeepsLongJobLeased runs a job three times longer than the
// visibility timeout with two workers: without the lease heartbeat the
// second worker claims it again while it still runs.
func TestHeartbeatKeepsLongJobLeased(t *testing.T) {
	q := Memory(WithVisibilityTimeout(60*time.Millisecond), WithPollInterval(2*time.Millisecond), WithConcurrency(2))
	var runs atomic.Int32
	done := make(chan struct{})
	Handle(q, func(context.Context, chargeArgs) error {
		if runs.Add(1) == 1 {
			time.Sleep(200 * time.Millisecond)
			close(done)
		}
		return nil
	})
	if err := Enqueue(context.Background(), q, chargeArgs{"o1"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { q.Run(ctx); close(stopped) }()
	<-done
	time.Sleep(50 * time.Millisecond)
	cancel()
	<-stopped
	if n := runs.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
	}
}

func TestTimeoutCancelsHandler(t *testing.T) {
	ctx := context.Background()
	q := Memory()
	if err := Timeout[chargeArgs](q, 20*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	var got error
	Handle(q, func(ctx context.Context, _ chargeArgs) error {
		select {
		case <-ctx.Done():
			got = ctx.Err()
		case <-time.After(5 * time.Second):
		}
		return got
	})
	if err := Enqueue(ctx, q, chargeArgs{"o1"}, MaxAttempts(1)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := q.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(got, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("handler ctx err = %v after %v, want DeadlineExceeded after 20ms", got, time.Since(start))
	}
	if err := Timeout[chargeArgs](struct{ Queue }{q}, time.Second); !errors.Is(err, ErrNoKindTimeout) {
		t.Fatalf("err = %v, want ErrNoKindTimeout", err)
	}
}
