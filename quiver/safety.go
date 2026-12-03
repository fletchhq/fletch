package quiver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrNoTx is returned by EnqueueTx when the queue cannot enqueue inside a
// caller's transaction, or does not accept that transaction type.
var ErrNoTx = errors.New("quiver: queue does not support transactional enqueue")

// ErrNoUnique is returned when a job is enqueued with UniqueKey on a queue
// that cannot enforce it.
var ErrNoUnique = errors.New("quiver: queue does not support unique jobs")

// ErrNoKindTimeout is returned by Timeout when the queue cannot set a run
// timeout per job kind.
var ErrNoKindTimeout = errors.New("quiver: queue does not support per-kind timeouts")

// UniqueKey makes the enqueue a no-op while a job with the same key is
// pending, scheduled, or running, so retried requests or webhooks enqueue a
// charge or a payout once. The key is free again once that job succeeds or
// is buried. A queue that cannot enforce it returns ErrNoUnique.
func UniqueKey(key string) EnqueueOption { return func(o *EnqueueOptions) { o.UniqueKey = key } }

// TxEnqueuer is implemented by queues that can enqueue inside the caller's
// database transaction, so the job exists only if the transaction commits.
// Which tx types a queue accepts is up to its backend; quiver/river takes a
// pgx.Tx.
type TxEnqueuer interface {
	EnqueueRawTx(ctx context.Context, tx any, kind string, payload []byte, opts EnqueueOptions) error
}

// TxBackend is implemented by backends that can store a job inside a
// transaction. Like UniqueBackend it must honour Job.UniqueKey when set.
type TxBackend interface {
	EnqueueTx(ctx context.Context, tx any, j Job, runAt time.Time) error
}

// UniqueBackend is implemented by backends that enforce Job.UniqueKey. It
// stores j unless a pending or running job has the same key.
type UniqueBackend interface {
	EnqueueUnique(ctx context.Context, j Job, runAt time.Time) error
}

// LeaseExtender is implemented by backends whose claim lease can be renewed
// while a handler runs. The engine calls it on a heartbeat, so a job that
// runs longer than the visibility timeout is not delivered a second time.
// It is a no-op for a stale Attempt.
type LeaseExtender interface {
	ExtendLease(ctx context.Context, j Job, now time.Time, lease time.Duration) error
}

// KindTimeout is implemented by queues that can bound how long a handler of
// one job kind runs. The queues NewQueue builds implement it.
type KindTimeout interface {
	// TimeoutRaw cancels the context of a kind's handler after d. d <= 0
	// removes the timeout.
	TimeoutRaw(kind string, d time.Duration)
}

// EnqueueTx adds a typed job inside tx: it becomes visible only when tx
// commits. It returns ErrNoTx when q cannot do that.
func EnqueueTx[T JobArgs](ctx context.Context, q Queue, tx any, args T, opts ...EnqueueOption) error {
	te, ok := q.(TxEnqueuer)
	if !ok {
		return ErrNoTx
	}
	payload, err := json.Marshal(args)
	if err != nil {
		return fmt.Errorf("quiver: encode %s: %w", args.Kind(), err)
	}
	var o EnqueueOptions
	for _, opt := range opts {
		opt(&o)
	}
	return te.EnqueueRawTx(ctx, tx, args.Kind(), payload, o)
}

// Timeout cancels the context of a T handler after d, and fails that
// attempt. The engine keeps renewing the job's lease while it runs, so d may
// be longer than the visibility timeout.
func Timeout[T JobArgs](q Queue, d time.Duration) error {
	kt, ok := q.(KindTimeout)
	if !ok {
		return ErrNoKindTimeout
	}
	var zero T
	kt.TimeoutRaw(zero.Kind(), d)
	return nil
}
