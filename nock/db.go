package nock

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Executor runs statements: a *Database or a *Transaction.
type Executor interface {
	Dialect() Dialect
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// DB is an Executor that can begin transactions.
type DB interface {
	Executor
	BeginTx(ctx context.Context, opts *sql.TxOptions) (*Transaction, error)
}

// QueryEvent describes one statement run through a Database or Transaction.
type QueryEvent struct {
	Op       string // "query" or "exec"
	SQL      string
	Args     []any
	Start    time.Time
	Duration time.Duration
	Err      error
	// Caller is the file:line of the first stack frame outside nock, its
	// drivers, database/sql, and pgx.
	Caller string
	// Context is the statement's context, so an observer can tie it to the
	// request or job that ran it. It is nil when the driver reports
	// statements without one.
	Context context.Context
}

// QueryObserver sees every statement. It is called synchronously from many
// goroutines and must not block.
type QueryObserver interface {
	ObserveQuery(QueryEvent)
}

// QueryObserverFunc adapts a function to QueryObserver.
type QueryObserverFunc func(QueryEvent)

// ObserveQuery calls f.
func (f QueryObserverFunc) ObserveQuery(e QueryEvent) { f(e) }

// Option configures Wrap.
type Option func(*Database)

// WithObserver reports every statement to o.
func WithObserver(o QueryObserver) Option {
	return func(d *Database) { d.AddObserver(o) }
}

// WithErrorMapper sets the function that turns driver errors into the
// sentinel errors (ErrUniqueViolation, ErrForeignKey). Drivers set it.
func WithErrorMapper(fn func(error) error) Option { return func(d *Database) { d.mapErr = fn } }

// WithBeginHook runs fn at the start of every transaction, before the
// caller's code, for per-transaction settings such as Postgres SET LOCAL.
func WithBeginHook(fn func(ctx context.Context, tx *Transaction) error) Option {
	return func(d *Database) { d.beginHooks = append(d.beginHooks, fn) }
}

// WithDriverEvents says the driver reports statements itself, through
// Observe from its own tracer, so the Database does not report the
// statements it runs as well.
func WithDriverEvents() Option { return func(d *Database) { d.driverEvents = true } }

// WithReplica sends read-only queries to replica: statements run with
// QueryContext outside a transaction that start with SELECT and take no row
// locks. A context from OnPrimary keeps them on the primary, for reads that
// must see the caller's own writes.
func WithReplica(replica *sql.DB) Option { return func(d *Database) { d.replica = replica } }

type primaryKey struct{}

// OnPrimary returns a context whose queries skip the read replica.
func OnPrimary(ctx context.Context) context.Context {
	return context.WithValue(ctx, primaryKey{}, true)
}

// Database is a *sql.DB with a dialect, error normalization, query
// observers, transaction hooks, and an optional read replica.
type Database struct {
	db         *sql.DB
	replica    *sql.DB
	dialect    Dialect
	mapErr     func(error) error
	beginHooks []func(context.Context, *Transaction) error
	// driverEvents: the driver calls Observe; record does nothing.
	driverEvents bool
	mu           sync.Mutex
	observers    atomic.Pointer[[]*observerSlot]
}

type observerSlot struct{ o QueryObserver }

// Wrap makes a Database of db. Drivers call it; use it directly for a
// *sql.DB opened elsewhere.
func Wrap(db *sql.DB, d Dialect, opts ...Option) *Database {
	out := &Database{db: db, dialect: d}
	for _, o := range opts {
		o(out)
	}
	return out
}

// Dialect returns the database's dialect.
func (d *Database) Dialect() Dialect { return d.dialect }

// StdDB returns the underlying *sql.DB. Statements run on it directly are
// not observed or normalized.
func (d *Database) StdDB() *sql.DB { return d.db }

// Close closes the database and its replica.
func (d *Database) Close() error {
	err := d.db.Close()
	if d.replica != nil {
		err = errors.Join(err, d.replica.Close())
	}
	return err
}

// AddObserver adds o and returns a function that removes it.
func (d *Database) AddObserver(o QueryObserver) (remove func()) {
	slot := &observerSlot{o}
	d.mu.Lock()
	defer d.mu.Unlock()
	var cur []*observerSlot
	if p := d.observers.Load(); p != nil {
		cur = *p
	}
	next := append(append([]*observerSlot(nil), cur...), slot)
	d.observers.Store(&next)
	return func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		var keep []*observerSlot
		for _, s := range *d.observers.Load() {
			if s != slot {
				keep = append(keep, s)
			}
		}
		d.observers.Store(&keep)
	}
}

// Observe reports e to the database's observers. Drivers whose own tracer
// sees statements (such as pgx's) call it instead of WithObserver.
func (d *Database) Observe(e QueryEvent) {
	p := d.observers.Load()
	if p == nil {
		return
	}
	for _, s := range *p {
		s.o.ObserveQuery(e)
	}
}

func (d *Database) observed() bool {
	p := d.observers.Load()
	return p != nil && len(*p) > 0
}

// NormalizeError maps a driver error to the sentinel errors, keeping the
// original in the chain.
func (d *Database) NormalizeError(err error) error {
	if err == nil || d.mapErr == nil {
		return err
	}
	return d.mapErr(err)
}

func (d *Database) normalizeError(err error) error { return d.NormalizeError(err) }

func (d *Database) record(ctx context.Context, op, query string, args []any, start time.Time, err error) {
	if d.driverEvents || !d.observed() {
		return
	}
	d.Observe(QueryEvent{Op: op, SQL: query, Args: args, Start: start, Duration: time.Since(start), Err: err, Caller: Caller(), Context: ctx})
}

// ExecContext runs a statement that returns no rows.
func (d *Database) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	start := time.Now()
	res, err := d.db.ExecContext(ctx, query, args...)
	d.record(ctx, "exec", query, args, start, err)
	return res, d.NormalizeError(err)
}

// QueryContext runs a statement that returns rows, on the replica when the
// statement is a plain read and a replica is set.
func (d *Database) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	db := d.db
	if d.replica != nil && ctx.Value(primaryKey{}) == nil && isPlainRead(query) {
		db = d.replica
	}
	start := time.Now()
	rows, err := db.QueryContext(ctx, query, args...)
	d.record(ctx, "query", query, args, start, err)
	return rows, d.NormalizeError(err)
}

func isPlainRead(query string) bool {
	q := strings.ToUpper(strings.TrimSpace(query))
	if !strings.HasPrefix(q, "SELECT") {
		return false
	}
	return !strings.Contains(q, " FOR UPDATE") && !strings.Contains(q, " FOR SHARE") &&
		!strings.Contains(q, " FOR NO KEY UPDATE") && !strings.Contains(q, " FOR KEY SHARE")
}

// BeginTx starts a transaction and runs the begin hooks. On SQLite a
// read-only transaction pins a connection and sets PRAGMA query_only on it
// until the transaction ends.
func (d *Database) BeginTx(ctx context.Context, opts *sql.TxOptions) (*Transaction, error) {
	var t *Transaction
	if opts != nil && opts.ReadOnly && d.dialect == SQLite {
		var err error
		if t, err = d.beginQueryOnly(ctx, opts); err != nil {
			return nil, err
		}
	} else {
		tx, err := d.db.BeginTx(ctx, opts)
		if err != nil {
			return nil, d.NormalizeError(err)
		}
		t = &Transaction{tx: tx, db: d}
	}
	for _, h := range d.beginHooks {
		if err := h(ctx, t); err != nil {
			_ = t.Rollback()
			return nil, err
		}
	}
	return t, nil
}

// beginQueryOnly sets query_only on a pinned connection rather than inside
// the transaction: database/sql rolls a transaction back on its own when
// its context is cancelled, after which the transaction can no longer reset
// the pragma and the pooled connection would stay read-only.
func (d *Database) beginQueryOnly(ctx context.Context, opts *sql.TxOptions) (*Transaction, error) {
	conn, err := d.db.Conn(ctx)
	if err != nil {
		return nil, d.NormalizeError(err)
	}
	t := &Transaction{db: d, conn: conn, ctx: ctx}
	if _, err := conn.ExecContext(ctx, "PRAGMA query_only = 1"); err != nil {
		t.releaseConn()
		return nil, err
	}
	if t.tx, err = conn.BeginTx(ctx, opts); err != nil {
		t.releaseConn()
		return nil, d.NormalizeError(err)
	}
	return t, nil
}

// Transaction is a *sql.Tx with its Database's dialect, observers, and error
// normalization.
type Transaction struct {
	tx  *sql.Tx
	db  *Database
	ctx context.Context
	// conn is the pinned connection of a SQLite read-only transaction.
	conn *sql.Conn
}

// WrapTx makes a Transaction of a *sql.Tx begun elsewhere, such as by a job
// queue that enqueues in the caller's transaction. Pass the driver's error
// mapper (WithErrorMapper(sqlite.NormalizeError)) for the sentinel errors.
// Commit and Rollback act on tx; options that need a *sql.DB (WithReplica,
// WithBeginHook) have no effect.
func WrapTx(tx *sql.Tx, d Dialect, opts ...Option) *Transaction {
	db := &Database{dialect: d}
	for _, o := range opts {
		o(db)
	}
	return &Transaction{tx: tx, db: db}
}

// Dialect returns the database's dialect.
func (t *Transaction) Dialect() Dialect { return t.db.dialect }

// StdTx returns the underlying *sql.Tx.
func (t *Transaction) StdTx() *sql.Tx { return t.tx }

func (t *Transaction) normalizeError(err error) error { return t.db.NormalizeError(err) }

// ExecContext runs a statement that returns no rows.
func (t *Transaction) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	start := time.Now()
	res, err := t.tx.ExecContext(ctx, query, args...)
	t.db.record(ctx, "exec", query, args, start, err)
	return res, t.db.NormalizeError(err)
}

// QueryContext runs a statement that returns rows.
func (t *Transaction) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	start := time.Now()
	rows, err := t.tx.QueryContext(ctx, query, args...)
	t.db.record(ctx, "query", query, args, start, err)
	return rows, t.db.NormalizeError(err)
}

// releaseConn resets query_only on the pinned connection and returns it to
// the pool, or discards it when the reset fails so no later caller gets a
// read-only connection.
func (t *Transaction) releaseConn() {
	conn := t.conn
	if conn == nil {
		return
	}
	t.conn = nil
	if _, err := conn.ExecContext(context.WithoutCancel(t.ctx), "PRAGMA query_only = 0"); err != nil {
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		return
	}
	conn.Close()
}

// Commit commits the transaction.
func (t *Transaction) Commit() error {
	defer t.releaseConn()
	return t.db.NormalizeError(t.tx.Commit())
}

// Rollback aborts the transaction.
func (t *Transaction) Rollback() error {
	defer t.releaseConn()
	return t.tx.Rollback()
}

var internalPkgs = map[string]bool{
	"github.com/fletchhq/fletch/nock":          true,
	"github.com/fletchhq/fletch/nock/sqlite":   true,
	"github.com/fletchhq/fletch/nock/postgres": true,
	"github.com/fletchhq/fletch/nock/migrate":  true,
	"database/sql": true,
	"runtime":      true,
}

// Caller returns file:line of the innermost stack frame outside nock, its
// drivers, database/sql, pgx, and the runtime, or "" when there is none.
func Caller() string {
	var pcs [48]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if f.Function != "" && !internalFrame(f.Function) {
			return f.File + ":" + strconv.Itoa(f.Line)
		}
		if !more {
			return ""
		}
	}
}

func internalFrame(fn string) bool {
	if strings.HasPrefix(fn, "github.com/jackc/") {
		return true
	}
	slash := strings.LastIndexByte(fn, '/')
	dot := strings.IndexByte(fn[slash+1:], '.')
	if dot < 0 {
		return false
	}
	return internalPkgs[fn[:slash+1+dot]]
}
