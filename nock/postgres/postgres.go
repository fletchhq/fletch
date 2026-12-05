// Package postgres opens PostgreSQL databases for nock on a native pgx/v5
// pool, with a database/sql view of the same pool, normalized constraint
// errors, statement tracing into nock query observers, per-transaction
// hooks for settings such as row-level security, a default statement
// timeout, and read replica routing.
package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// DB is a nock database on a pgx pool.
type DB struct {
	*nock.Database
	pool           *pgxpool.Pool
	replica        *pgxpool.Pool
	acquireTimeout time.Duration
	stmts          stmtCache
}

// Pool returns the primary pgx pool, for pgx-native work such as COPY.
// Statements run on it are traced to the database's observers.
func (d *DB) Pool() *pgxpool.Pool { return d.pool }

// ReplicaPool returns the read replica's pool, or nil.
func (d *DB) ReplicaPool() *pgxpool.Pool { return d.replica }

// Close closes the database/sql views and the pools.
func (d *DB) Close() error {
	err := d.Database.Close()
	d.pool.Close()
	if d.replica != nil {
		d.replica.Close()
	}
	return err
}

// Migrator returns a migrator for the migrations at the root of fsys. It
// holds a Postgres advisory lock while it works, so replicas of an app may
// all run it at startup.
func (d *DB) Migrator(fsys fs.FS, opts ...migrate.Option) *migrate.Migrator {
	return migrate.New(d.Database, fsys, opts...)
}

type config struct {
	maxConns, minConns int32
	maxConnLifetime    time.Duration
	acquireTimeout     time.Duration
	statementTimeout   time.Duration
	replicaDSN         string
	observers          []nock.QueryObserver
	txHooks            []func(context.Context, *nock.Transaction) error
}

// Option configures Open.
type Option func(*config)

// WithMaxConns caps the pool size.
func WithMaxConns(n int32) Option { return func(c *config) { c.maxConns = n } }

// WithMinConns keeps n connections open.
func WithMinConns(n int32) Option { return func(c *config) { c.minConns = n } }

// WithMaxConnLifetime closes connections older than d.
func WithMaxConnLifetime(d time.Duration) Option { return func(c *config) { c.maxConnLifetime = d } }

// WithAcquireTimeout bounds how long the database/sql view waits for a free
// pool connection.
func WithAcquireTimeout(d time.Duration) Option { return func(c *config) { c.acquireTimeout = d } }

// WithStatementTimeout sets the server's statement_timeout on every
// connection.
func WithStatementTimeout(d time.Duration) Option {
	return func(c *config) { c.statementTimeout = d }
}

// WithReplica opens a second pool for dsn and routes plain reads outside
// transactions to it; see nock.WithReplica and nock.OnPrimary.
func WithReplica(dsn string) Option { return func(c *config) { c.replicaDSN = dsn } }

// WithObserver reports every statement on either pool, through pgx's
// tracer, to o.
func WithObserver(o nock.QueryObserver) Option {
	return func(c *config) { c.observers = append(c.observers, o) }
}

// WithTxHook runs fn at the start of every nock transaction, for example to
// SetLocal the tenant that row-level security policies read.
func WithTxHook(fn func(ctx context.Context, tx *nock.Transaction) error) Option {
	return func(c *config) { c.txHooks = append(c.txHooks, fn) }
}

// Open parses dsn and builds the pools. pgxpool connects lazily, so Open
// does no I/O unless WithMinConns asks for connections. Errors never contain
// the DSN.
func Open(ctx context.Context, dsn string, opts ...Option) (*DB, error) {
	var cfg config
	for _, o := range opts {
		o(&cfg)
	}
	tr := &tracer{}
	out := &DB{acquireTimeout: cfg.acquireTimeout}
	pool, err := newPool(ctx, dsn, &cfg, tr, &out.stmts)
	if err != nil {
		return nil, err
	}
	out.pool = pool
	nockOpts := []nock.Option{nock.WithErrorMapper(NormalizeError), nock.WithDriverEvents(), nock.WithBeginHook(statementTimeoutHook)}
	for _, h := range cfg.txHooks {
		nockOpts = append(nockOpts, nock.WithBeginHook(h))
	}
	if cfg.replicaDSN != "" {
		out.replica, err = newPool(ctx, cfg.replicaDSN, &cfg, tr, &out.stmts)
		if err != nil {
			pool.Close()
			return nil, fmt.Errorf("postgres: replica: %w", err)
		}
		nockOpts = append(nockOpts, nock.WithReplica(sqlView(out.replica, cfg.acquireTimeout)))
	}
	out.Database = nock.Wrap(sqlView(pool, cfg.acquireTimeout), nock.Postgres, nockOpts...)
	tr.db = out.Database
	for _, o := range cfg.observers {
		out.AddObserver(o)
	}
	return out, nil
}

func newPool(ctx context.Context, dsn string, cfg *config, tr *tracer, stmts *stmtCache) (*pgxpool.Pool, error) {
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("postgres: invalid DSN (details withheld because the DSN may hold a password)")
	}
	if cfg.maxConns > 0 {
		pc.MaxConns = cfg.maxConns
	}
	if cfg.minConns > 0 {
		pc.MinConns = cfg.minConns
	}
	if cfg.maxConnLifetime > 0 {
		pc.MaxConnLifetime = cfg.maxConnLifetime
	}
	if cfg.statementTimeout > 0 {
		pc.ConnConfig.RuntimeParams["statement_timeout"] = strconv.FormatInt(cfg.statementTimeout.Milliseconds(), 10)
	}
	pc.ConnConfig.Tracer = tr
	pc.BeforeClose = stmts.forget
	return pgxpool.NewWithConfig(ctx, pc)
}

// sqlView is a *sql.DB over pool. It keeps no idle connections of its own:
// pool already keeps them warm, and a connection idle in database/sql is one
// the native pgx paths (QueryRows, SendBatch) cannot acquire. Closing a view
// connection only releases it to pool.
func sqlView(pool *pgxpool.Pool, acquireTimeout time.Duration) *sql.DB {
	db := sql.OpenDB(acquireConnector{stdlib.GetPoolConnector(pool), acquireTimeout})
	db.SetMaxIdleConns(0)
	return db
}

type acquireConnector struct {
	driver.Connector
	timeout time.Duration
}

func (c acquireConnector) Connect(ctx context.Context) (driver.Conn, error) {
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	return c.Connector.Connect(ctx)
}

type tracer struct{ db *nock.Database }

type traceKey struct{}

type traceStart struct {
	sql    string
	args   []any
	start  time.Time
	caller string
}

func (t *tracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if t.db == nil || !t.db.Observed() {
		return ctx
	}
	return context.WithValue(ctx, traceKey{}, traceStart{sql: data.SQL, args: data.Args, start: time.Now(), caller: nock.Caller()})
}

func (t *tracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	s, ok := ctx.Value(traceKey{}).(traceStart)
	if !ok || t.db == nil {
		return
	}
	op := "exec"
	if data.CommandTag.Select() || isQuery(s.sql) {
		op = "query"
	}
	t.db.Observe(nock.QueryEvent{Op: op, SQL: s.sql, Args: s.args, Start: s.start, Duration: time.Since(s.start), Err: data.Err, Caller: s.caller, Context: ctx})
}

func isQuery(sql string) bool {
	for i := 0; i < len(sql); i++ {
		switch sql[i] {
		case ' ', '\t', '\n', '\r':
			continue
		}
		return len(sql)-i >= 6 && (sql[i:i+6] == "SELECT" || sql[i:i+6] == "select")
	}
	return false
}

// NormalizeError wraps SQLSTATE 23505 with nock.ErrUniqueViolation and 23503
// with nock.ErrForeignKey.
func NormalizeError(err error) error {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) {
		return err
	}
	switch pe.Code {
	case "23505":
		return fmt.Errorf("%w: %w", nock.ErrUniqueViolation, err)
	case "23503":
		return fmt.Errorf("%w: %w", nock.ErrForeignKey, err)
	}
	return err
}

// SetLocal sets a configuration parameter for the rest of the current
// transaction (SET LOCAL), with the value bound as a parameter. Row-level
// security policies read it with current_setting(key).
func SetLocal(ctx context.Context, tx nock.Executor, key, value string) error {
	_, err := tx.ExecContext(ctx, "SELECT set_config($1, $2, true)", key, value)
	return err
}

type timeoutKey struct{}

// StatementTimeout returns a context whose transactions run with
// statement_timeout set to d on the server, and whose other statements are
// canceled by the client after d.
func StatementTimeout(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx = context.WithValue(ctx, timeoutKey{}, d)
	return context.WithTimeout(ctx, d)
}

func statementTimeoutHook(ctx context.Context, tx *nock.Transaction) error {
	d, ok := ctx.Value(timeoutKey{}).(time.Duration)
	if !ok {
		return nil
	}
	return SetLocal(ctx, tx, "statement_timeout", strconv.FormatInt(d.Milliseconds(), 10))
}
