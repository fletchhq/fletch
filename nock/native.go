package nock

import (
	"context"
)

// RowsQuerier is implemented by executors that run a query on their
// driver's native API and hand each row to fn, without database/sql's
// per-query allocations. nock/postgres's DB implements it on the pgx pool.
// All, One, Scalar, Preload, and SendBatch use it when the executor has it;
// errors it returns are already normalized.
type RowsQuerier interface {
	QueryRows(ctx context.Context, query string, args []any, fn func(RowScanner) error) error
}

// ReadsFromReplica reports whether a Database with a read replica would run
// query, with QueryContext and outside a transaction, on the replica: a
// plain SELECT that takes no row locks, in a context not from OnPrimary.
// Drivers with their own query path use it to route the same way.
func ReadsFromReplica(ctx context.Context, query string) bool {
	return ctx.Value(primaryKey{}) == nil && isPlainRead(query)
}

// Observed reports whether the database has a query observer. Drivers that
// report statements through Observe check it first, so an unobserved
// database pays nothing for tracing.
func (d *Database) Observed() bool { return d.observed() }

// Batch is a list of queries that SendBatch runs together.
type Batch struct {
	items []batchItem
}

type batchItem struct {
	q    Query
	scan func(RowScanner) error
	done func() error
}

// BatchStatement is one query of a Batch, as a BatchRunner receives it.
type BatchStatement struct {
	SQL  string
	Args []any
	// Scan is called for each row the statement returns, in order.
	Scan func(RowScanner) error
	// Done, when set, is called after the last row, before the next
	// statement.
	Done func() error
}

// Queue adds q to the batch, with fn called for each row it returns.
func (b *Batch) Queue(q Query, fn func(RowScanner) error) {
	b.items = append(b.items, batchItem{q: q, scan: fn})
}

// Len returns the number of queued queries.
func (b *Batch) Len() int { return len(b.items) }

// QueueOne adds q to b, scanning its first row into dst as One does.
// SendBatch returns ErrNotFound when q returns no row.
func QueueOne[T any](b *Batch, q Query, dst *T) {
	found := false
	b.items = append(b.items, batchItem{q: q, scan: func(s RowScanner) error {
		if found {
			return nil
		}
		found = true
		return scanInto(s, dst)
	}, done: func() error {
		if !found {
			return ErrNotFound
		}
		return nil
	}})
}

// QueueAll adds q to b, appending every row to dst as All does.
func QueueAll[T any](b *Batch, q Query, dst *[]T) {
	b.Queue(q, func(s RowScanner) error {
		var v T
		if err := scanInto(s, &v); err != nil {
			return err
		}
		*dst = append(*dst, v)
		return nil
	})
}

// BatchRunner is implemented by executors that send a whole batch in one
// round trip, such as nock/postgres's DB. A BatchRunner must run each
// statement as if it were sent alone: on Postgres, a Sync after each one, so
// no two share an implicit transaction.
type BatchRunner interface {
	RunBatch(ctx context.Context, stmts []BatchStatement) error
}

// SendBatch runs the queries of b in order and returns the first error.
// An executor that implements BatchRunner gets them in one round trip; any
// other runs them one at a time and stops at the first error. A BatchRunner
// has already sent the later queries, so they still run. Each query is still
// its own statement: a batch saves round trips, not statements or
// transactions.
func SendBatch(ctx context.Context, ex Executor, b *Batch) error {
	if len(b.items) == 0 {
		return nil
	}
	d := ex.Dialect()
	stmts := make([]BatchStatement, len(b.items))
	for i, it := range b.items {
		s, args, err := it.q.ToSQL(d)
		if err != nil {
			return err
		}
		stmts[i] = BatchStatement{SQL: s, Args: args, Scan: it.scan, Done: it.done}
	}
	if r, ok := ex.(BatchRunner); ok {
		return r.RunBatch(ctx, stmts)
	}
	for _, st := range stmts {
		if err := eachSQL(ctx, ex, st.SQL, st.Args, st.Scan); err != nil {
			return err
		}
		if st.Done != nil {
			if err := st.Done(); err != nil {
				return err
			}
		}
	}
	return nil
}
