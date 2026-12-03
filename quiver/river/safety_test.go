package river_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/jackc/pgx/v5"
)

type payout struct {
	ID string `json:"id"`
}

func (payout) Kind() string { return "payout" }

func TestEnqueueTxCommitsWithAppTransaction(t *testing.T) {
	pool := testPool(t)
	q := newQueue(t, pool, freshSchema(t, pool))
	ctx := t.Context()
	for _, commit := range []bool{false, true} {
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if err := quiver.EnqueueTx(ctx, q, tx, payout{"p1"}); err != nil {
				return err
			}
			if !commit {
				return errRollback
			}
			return nil
		})
		if err != nil && err != errRollback {
			t.Fatal(err)
		}
	}
	if err := quiver.EnqueueTx(ctx, q, &sql.Tx{}, payout{"p1"}); !errors.Is(err, quiver.ErrNoTx) {
		t.Fatalf("*sql.Tx: err = %v, want ErrNoTx", err)
	}
	var calls atomic.Int32
	quiver.Handle(q, func(context.Context, payout) error { calls.Add(1); return nil })
	if n, err := q.RunDue(ctx); err != nil || n != 1 || calls.Load() != 1 {
		t.Fatalf("n=%d calls=%d err=%v; want only the committed job", n, calls.Load(), err)
	}
}

func TestUniqueKeyAcrossConcurrentEnqueues(t *testing.T) {
	pool := testPool(t)
	q := newQueue(t, pool, freshSchema(t, pool))
	ctx := t.Context()
	if err := q.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			errs <- quiver.Enqueue(ctx, q, payout{"p1"}, quiver.UniqueKey("payout:p1"))
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return quiver.EnqueueTx(ctx, q, tx, payout{"p1"}, quiver.UniqueKey("payout:p1"))
	})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	quiver.Handle(q, func(context.Context, payout) error { calls.Add(1); return nil })
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v; want one job for the key", n, err)
	}
	if err := quiver.Enqueue(ctx, q, payout{"p1"}, quiver.UniqueKey("payout:p1")); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.RunDue(ctx); n != 1 || calls.Load() != 2 {
		t.Fatalf("after success the key is free: RunDue = %d, calls = %d", n, calls.Load())
	}
}

func TestLeaseHeartbeatPreventsRedelivery(t *testing.T) {
	pool := testPool(t)
	q := newQueue(t, pool, freshSchema(t, pool),
		quiver.WithVisibilityTimeout(300*time.Millisecond), quiver.WithPollInterval(10*time.Millisecond), quiver.WithConcurrency(2))
	var runs atomic.Int32
	done := make(chan struct{})
	quiver.Handle(q, func(context.Context, payout) error {
		if runs.Add(1) == 1 {
			time.Sleep(time.Second)
			close(done)
		}
		return nil
	})
	if err := quiver.Enqueue(t.Context(), q, payout{"p1"}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	stopped := make(chan struct{})
	go func() { q.Run(ctx); close(stopped) }()
	<-done
	cancel()
	<-stopped
	if n := runs.Load(); n != 1 {
		t.Fatalf("handler ran %d times, want 1", n)
	}
}
