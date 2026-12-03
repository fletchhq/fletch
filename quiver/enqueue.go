package quiver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ErrNoTx is returned by EnqueueTx when the queue cannot enqueue inside a
// caller's transaction, or does not accept that transaction type.
var ErrNoTx = errors.New("quiver: queue does not support transactional enqueue")

// ErrNoUnique is returned when a job is enqueued with Unique on a queue
// that cannot enforce it.
var ErrNoUnique = errors.New("quiver: queue does not support unique jobs")

// EnqueueOptions is the resolved form of the EnqueueOption values.
type EnqueueOptions struct {
	Queue    string
	Priority int
	// RunAt is the earliest delivery time. Zero means now plus Delay.
	RunAt time.Time
	Delay time.Duration
	// MaxAttempts overrides the queue default when positive.
	MaxAttempts int
	Timeout     time.Duration
	UniqueKey   string
	UniqueFor   time.Duration
	Tags        []string
	Meta        map[string]string
}

// EnqueueOption customizes one enqueue.
type EnqueueOption func(*EnqueueOptions)

// OnQueue puts the job on the named queue. Run works only the queues it
// has lanes for; see Queues.
func OnQueue(name string) EnqueueOption { return func(o *EnqueueOptions) { o.Queue = name } }

// Priority orders due jobs of one queue: 1 runs first, 4 last.
func Priority(p int) EnqueueOption { return func(o *EnqueueOptions) { o.Priority = p } }

// At delivers the job no earlier than t.
func At(t time.Time) EnqueueOption { return func(o *EnqueueOptions) { o.RunAt = t } }

// In delivers the job no earlier than d from now, by the queue's clock.
func In(d time.Duration) EnqueueOption { return func(o *EnqueueOptions) { o.Delay = d } }

// MaxAttempts sets how many times the job is delivered before it is buried.
func MaxAttempts(n int) EnqueueOption { return func(o *EnqueueOptions) { o.MaxAttempts = n } }

// Timeout cancels the handler's context after d on each attempt.
func Timeout(d time.Duration) EnqueueOption { return func(o *EnqueueOptions) { o.Timeout = d } }

// UniqueOption customizes Unique.
type UniqueOption func(*EnqueueOptions)

// UniqueFor keeps the key taken for d after the enqueue, even once the job
// has finished, so a job runs at most once per window.
func UniqueFor(d time.Duration) UniqueOption { return func(o *EnqueueOptions) { o.UniqueFor = d } }

// Unique makes the enqueue a no-op while a job with the same key is pending
// or running, so retried requests or webhooks enqueue a charge once. The
// enqueue returns the existing job's ID. A queue that cannot enforce it
// returns ErrNoUnique.
func Unique(key string, opts ...UniqueOption) EnqueueOption {
	return func(o *EnqueueOptions) {
		o.UniqueKey = key
		for _, fn := range opts {
			fn(o)
		}
	}
}

// Tags labels the job for filtering in tools.
func Tags(tags ...string) EnqueueOption {
	return func(o *EnqueueOptions) { o.Tags = append(o.Tags, tags...) }
}

// Meta attaches a string value to the job.
func Meta(key, value string) EnqueueOption {
	return func(o *EnqueueOptions) {
		if o.Meta == nil {
			o.Meta = map[string]string{}
		}
		o.Meta[key] = value
	}
}

// EnqueueItem is one job to enqueue: a kind, its JSON payload, and options.
type EnqueueItem struct {
	Kind    string
	Payload json.RawMessage
	Options EnqueueOptions
	err     error
}

// NewEnqueueItem encodes args with its JobDefaults and opts, for
// EnqueueMany. An encoding error is returned by the enqueue.
func NewEnqueueItem[T JobArgs](args T, opts ...EnqueueOption) EnqueueItem {
	item := EnqueueItem{Kind: args.Kind()}
	item.Payload, item.err = json.Marshal(args)
	if item.err != nil {
		item.err = fmt.Errorf("quiver: encode %s: %w", item.Kind, item.err)
	}
	if d, ok := any(args).(JobArgsWithDefaults); ok {
		def := d.Defaults()
		item.Options = EnqueueOptions{
			Queue: def.Queue, Priority: def.Priority, MaxAttempts: def.MaxAttempts,
			Timeout: def.Timeout, UniqueKey: def.UniqueKey, UniqueFor: def.UniqueFor,
		}
	}
	for _, opt := range opts {
		opt(&item.Options)
	}
	return item
}

// Enqueue adds a typed job and returns its ID.
func Enqueue[T JobArgs](ctx context.Context, q Queue, args T, opts ...EnqueueOption) (string, error) {
	ids, err := q.EnqueueRaw(ctx, NewEnqueueItem(args, opts...))
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

// EnqueueTx adds a typed job inside tx: it becomes visible only when tx
// commits. tx is a *sql.Tx, a value with StdTx() *sql.Tx such as a
// *nock.Transaction, or a type the driver knows, such as pgx.Tx for
// quiver/postgres. It returns ErrNoTx when q cannot use tx.
func EnqueueTx[T JobArgs](ctx context.Context, q Queue, tx any, args T, opts ...EnqueueOption) (string, error) {
	ids, err := q.EnqueueRawTx(ctx, tx, NewEnqueueItem(args, opts...))
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

// EnqueueMany adds items in one batch where the driver can, and returns
// their IDs in order.
func EnqueueMany(ctx context.Context, q Queue, items ...EnqueueItem) ([]string, error) {
	return q.EnqueueRaw(ctx, items...)
}

// StdTx returns the *sql.Tx in tx: tx itself, or the result of its
// StdTx() method.
func StdTx(tx any) (*sql.Tx, bool) {
	switch t := tx.(type) {
	case *sql.Tx:
		return t, t != nil
	case interface{ StdTx() *sql.Tx }:
		s := t.StdTx()
		return s, s != nil
	}
	return nil, false
}
