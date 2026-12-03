package postgres

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/data"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// Pool is a native pgx pool with a *sql.DB view of the same connections.
// The embedded *sql.DB works with everything in data that takes one.
type Pool struct {
	*sql.DB
	pool      *pgxpool.Pool
	replica   *pgxpool.Pool
	replicaDB *sql.DB
	desc      data.Description
}

// Pool returns the pgx pool, for pgx-native work such as COPY or batches.
func (p *Pool) Pool() *pgxpool.Pool { return p.pool }

// Replica returns a *sql.DB on the read replica set with WithReplica, or the
// primary's when there is none, so read paths can always call it.
func (p *Pool) Replica() *sql.DB {
	if p.replicaDB != nil {
		return p.replicaDB
	}
	return p.DB
}

// ReplicaPool returns the read replica's pgx pool, or nil.
func (p *Pool) ReplicaPool() *pgxpool.Pool { return p.replica }

// Describe reports the provider, pool settings, and connection facts with
// no credentials.
func (p *Pool) Describe() data.Description {
	set := make(map[string]string, len(p.desc.Settings))
	for k, v := range p.desc.Settings {
		set[k] = v
	}
	return data.Description{Provider: p.desc.Provider, Settings: set}
}

// Close closes the *sql.DB views and the primary pool. A replica pool passed
// to WithReplica belongs to the caller and stays open.
func (p *Pool) Close() error {
	err := p.DB.Close()
	if p.replicaDB != nil {
		err = errors.Join(err, p.replicaDB.Close())
	}
	p.pool.Close()
	return err
}

type poolConfig struct {
	maxConns, minConns int32
	maxConnLifetime    time.Duration
	acquireTimeout     time.Duration
	statementTimeout   time.Duration
	replica            *pgxpool.Pool
	observer           data.Observer
}

// PoolOption configures OpenPool.
type PoolOption func(*poolConfig)

// WithMaxConns caps the pool size (pgx's default is 4 or the CPU count).
func WithMaxConns(n int32) PoolOption { return func(c *poolConfig) { c.maxConns = n } }

// WithMinConns keeps n connections open.
func WithMinConns(n int32) PoolOption { return func(c *poolConfig) { c.minConns = n } }

// WithMaxConnLifetime closes connections older than d.
func WithMaxConnLifetime(d time.Duration) PoolOption {
	return func(c *poolConfig) { c.maxConnLifetime = d }
}

// WithAcquireTimeout bounds how long the *sql.DB view waits for a free pool
// connection.
func WithAcquireTimeout(d time.Duration) PoolOption {
	return func(c *poolConfig) { c.acquireTimeout = d }
}

// WithStatementTimeout sets the server's statement_timeout on every
// connection. For one call, give it a context with a deadline: pgx sends
// Postgres a cancel request when the context ends.
func WithStatementTimeout(d time.Duration) PoolOption {
	return func(c *poolConfig) { c.statementTimeout = d }
}

// WithReplica adds a read replica pool. Pool.Replica returns a *sql.DB on
// it; the caller keeps ownership of the pool.
func WithReplica(replica *pgxpool.Pool) PoolOption {
	return func(c *poolConfig) { c.replica = replica }
}

// WithObserver reports every statement on the pool, through pgx's
// QueryTracer, to o, which may be an obs tracer or metrics recorder.
func WithObserver(o data.Observer) PoolOption { return func(c *poolConfig) { c.observer = o } }

// OpenPool parses dsn and builds a pgx pool. pgxpool connects lazily, so it
// does no I/O unless WithMinConns asks for connections. Errors never contain
// the DSN's credentials.
func OpenPool(ctx context.Context, dsn string, opts ...PoolOption) (*Pool, error) {
	var cfg poolConfig
	for _, o := range opts {
		o(&cfg)
	}
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		msg := strings.ReplaceAll(err.Error(), dsn, data.Redacted)
		return nil, fmt.Errorf("postgres: invalid DSN %s: %s", data.RedactDSN(dsn), data.RedactDSN(msg))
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
	if cfg.observer != nil {
		pc.ConnConfig.Tracer = observerTracer{cfg.observer}
	}
	pool, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		return nil, fmt.Errorf("postgres: open pool %s: %s", data.RedactDSN(dsn), data.RedactDSN(strings.ReplaceAll(err.Error(), dsn, data.Redacted)))
	}
	out := &Pool{
		DB:   sql.OpenDB(acquireConnector{stdlib.GetPoolConnector(pool), cfg.acquireTimeout}),
		pool: pool,
	}
	if cfg.replica != nil {
		out.replica = cfg.replica
		out.replicaDB = sql.OpenDB(acquireConnector{stdlib.GetPoolConnector(cfg.replica), cfg.acquireTimeout})
	}
	cc := pc.ConnConfig
	set := map[string]string{
		"dsn":               data.RedactDSN(dsn),
		"host":              cc.Host,
		"port":              strconv.Itoa(int(cc.Port)),
		"database":          cc.Database,
		"user":              cc.User,
		"tls":               strconv.FormatBool(cc.TLSConfig != nil),
		"max_conns":         strconv.Itoa(int(pc.MaxConns)),
		"min_conns":         strconv.Itoa(int(pc.MinConns)),
		"max_conn_lifetime": pc.MaxConnLifetime.String(),
		"replica":           strconv.FormatBool(cfg.replica != nil),
	}
	if cc.Password != "" {
		set["password"] = data.Redacted
	}
	if cfg.acquireTimeout > 0 {
		set["acquire_timeout"] = cfg.acquireTimeout.String()
	}
	if cfg.statementTimeout > 0 {
		set["statement_timeout"] = cfg.statementTimeout.String()
	}
	out.desc = data.Description{Provider: "data.postgres", Settings: set}
	return out, nil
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

// observerTracer bridges pgx's QueryTracer to data.Observer.
type observerTracer struct{ o data.Observer }

type traceEndKey struct{}

func (t observerTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	op := data.OpExec
	if q := strings.TrimSpace(d.SQL); len(q) >= 6 && (strings.EqualFold(q[:6], "SELECT") || strings.EqualFold(q[:4], "WITH")) {
		op = data.OpQuery
	}
	ctx, end := t.o.StartQuery(ctx, op, d.SQL)
	return context.WithValue(ctx, traceEndKey{}, end)
}

func (t observerTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryEndData) {
	if end, ok := ctx.Value(traceEndKey{}).(func(error)); ok {
		end(d.Err)
	}
}
