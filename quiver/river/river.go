// Package river is a Postgres-backed quiver.Queue that stores jobs as River
// jobs (github.com/riverqueue/river) through pgx v5.
//
// Jobs live in River's own river_job table, created by River's migrations, and
// are inserted through a River client, so River tooling (River UI, JobList,
// JobCancel, InsertTx inside an app transaction) sees and acts on them. The
// quiver engine, not River's producer, claims and runs them: River fetches by
// queue and on the database clock, while the quiver contract needs per-kind
// delivery, a visibility lease, and an injectable clock. See README.md for the
// differences from quiver/goqite.
package river

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	riverqueue "github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

// Defaults for the options.
const (
	DefaultQueue          = "quiver"
	DefaultSchedulesTable = "quiver_schedules"
)

var (
	identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	queueRe = regexp.MustCompile(`^[a-z0-9]+(?:[_-][a-z0-9]+)*$`)
)

const (
	encodingKey    = "quiver_encoding"
	encodingBase64 = "base64"
	uniqueMetaKey  = "quiver_unique"
	migrateLockKey = 0x71756976 // "quiv"
)

type options struct {
	schema         string
	queue          string
	schedules      string
	skipMigrations bool
	quiver         []quiver.Option
}

// Option configures a Queue.
type Option func(*options)

// WithSchema puts River's tables and the schedules table in an existing
// Postgres schema instead of the search_path.
func WithSchema(name string) Option { return func(o *options) { o.schema = name } }

// WithQueueName sets the River queue that quiver jobs are inserted into and
// claimed from. Do not run River workers on this queue.
func WithQueueName(name string) Option { return func(o *options) { o.queue = name } }

// WithSchedulesTable sets the table that holds periodic schedule leases.
func WithSchedulesTable(name string) Option { return func(o *options) { o.schedules = name } }

// WithoutMigrations skips River's migrations on first use, for apps that run
// them with the river CLI. The schedules table is still created.
func WithoutMigrations() Option { return func(o *options) { o.skipMigrations = true } }

// WithQuiverOptions passes engine options such as quiver.WithClock and
// quiver.WithConcurrency.
func WithQuiverOptions(opts ...quiver.Option) Option {
	return func(o *options) { o.quiver = append(o.quiver, opts...) }
}

// Queue is a quiver.Queue and quiver.Periodic stored in Postgres through
// River.
type Queue struct {
	quiver.Queue
	b *backend
}

var (
	_ quiver.Queue       = (*Queue)(nil)
	_ quiver.Periodic    = (*Queue)(nil)
	_ quiver.Inspector   = (*Queue)(nil)
	_ quiver.TxEnqueuer  = (*Queue)(nil)
	_ quiver.KindTimeout = (*Queue)(nil)
)

// New returns a queue on pool. It does no I/O: River's migrations and the
// schedules table run on Start or on first use. The pool stays the caller's
// to close.
func New(pool *pgxpool.Pool, opts ...Option) (*Queue, error) {
	if pool == nil {
		return nil, errors.New("quiver/river: nil *pgxpool.Pool")
	}
	return build(pool, false, false, opts)
}

// Open parses dsn and returns a queue on a pool it owns; Close closes it.
// Like New it does no I/O.
func Open(dsn string, opts ...Option) (*Queue, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("quiver/river: invalid DSN")
	}
	cfg.MinConns, cfg.MinIdleConns = 0, 0
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		return nil, fmt.Errorf("quiver/river: %w", err)
	}
	q, err := build(pool, true, true, opts)
	if err != nil {
		pool.Close()
		return nil, err
	}
	return q, nil
}

func build(pool *pgxpool.Pool, owned, fromDSN bool, opts []Option) (*Queue, error) {
	o := options{queue: DefaultQueue, schedules: DefaultSchedulesTable}
	for _, fn := range opts {
		fn(&o)
	}
	if o.schema != "" && !identRe.MatchString(o.schema) {
		return nil, fmt.Errorf("quiver/river: invalid schema %q", o.schema)
	}
	if !identRe.MatchString(o.schedules) {
		return nil, fmt.Errorf("quiver/river: invalid schedules table %q", o.schedules)
	}
	if len(o.queue) > 64 || !queueRe.MatchString(o.queue) {
		return nil, fmt.Errorf("quiver/river: invalid River queue name %q", o.queue)
	}
	cfg := quiver.NewConfig(o.quiver...)
	client, err := riverqueue.NewClient(riverpgxv5.New(pool), &riverqueue.Config{
		Schema: o.schema,
		Test:   riverqueue.TestConfig{Time: clock(cfg.Clock)},
	})
	if err != nil {
		return nil, fmt.Errorf("quiver/river: %w", err)
	}
	b := &backend{pool: pool, owned: owned, client: client, o: o, clock: cfg.Clock}
	b.jobs = qualify(o.schema, "river_job")
	b.sched = qualify(o.schema, o.schedules)
	return &Queue{
		Queue: quiver.NewQueue(b, cfg, quiver.Description{Provider: "quiver.river", Settings: settings(pool, o, fromDSN)}),
		b:     b,
	}, nil
}

func qualify(schema, table string) string {
	if schema == "" {
		return pgx.Identifier{table}.Sanitize()
	}
	return pgx.Identifier{schema, table}.Sanitize()
}

func settings(pool *pgxpool.Pool, o options, fromDSN bool) map[string]string {
	s := map[string]string{
		"river_queue":     o.queue,
		"schedules_table": o.schedules,
		"migrations":      strconv.FormatBool(!o.skipMigrations),
	}
	if o.schema != "" {
		s["schema"] = o.schema
	}
	cc := pool.Config().ConnConfig
	s["host"] = cc.Host
	s["port"] = strconv.Itoa(int(cc.Port))
	s["database"] = cc.Database
	s["user"] = cc.User
	if cc.Password != "" {
		s["password"] = quiver.Redacted
	}
	if fromDSN {
		s["dsn"] = quiver.Redacted
	}
	return s
}

// EveryRaw implements quiver.Periodic. Schedules are leased through a row per
// name in the schedules table, so each occurrence runs on one worker.
func (q *Queue) EveryRaw(name string, s quiver.Schedule, fn func(context.Context) error) error {
	return q.Queue.(quiver.Periodic).EveryRaw(name, s, fn)
}

// BackoffRaw implements quiver.KindBackoff.
func (q *Queue) BackoffRaw(kind string, fn func(attempt int) time.Duration) {
	q.Queue.(quiver.KindBackoff).BackoffRaw(kind, fn)
}

// EnqueueRawTx implements quiver.TxEnqueuer: tx must be a pgx.Tx, and the
// job is inserted inside it, so it exists only if tx commits.
func (q *Queue) EnqueueRawTx(ctx context.Context, tx any, kind string, payload []byte, opts quiver.EnqueueOptions) error {
	return q.Queue.(quiver.TxEnqueuer).EnqueueRawTx(ctx, tx, kind, payload, opts)
}

// TimeoutRaw implements quiver.KindTimeout.
func (q *Queue) TimeoutRaw(kind string, d time.Duration) {
	q.Queue.(quiver.KindTimeout).TimeoutRaw(kind, d)
}

// Kinds implements quiver.Inspector.
func (q *Queue) Kinds() []string { return q.Queue.(quiver.Inspector).Kinds() }

// Schedules implements quiver.Inspector.
func (q *Queue) Schedules() []quiver.ScheduleInfo { return q.Queue.(quiver.Inspector).Schedules() }

// Start runs River's migrations and creates the schedules table, if that has
// not happened yet. Calling it is optional: the first operation does the same.
func (q *Queue) Start(ctx context.Context) error { return q.b.init(ctx) }

// Close closes the pool when the queue opened it with Open.
func (q *Queue) Close() {
	if q.b.owned {
		q.b.pool.Close()
	}
}

// River returns the insert-only River client behind q, for River features
// quiver does not cover, such as JobList and JobCancel. quiver.EnqueueTx and
// quiver.UniqueKey cover transactional and unique inserts. To have the quiver
// handlers run a job inserted this way, insert it into the queue's River queue
// (DefaultQueue unless WithQueueName).
func River(q quiver.Queue) (*riverqueue.Client[pgx.Tx], bool) {
	rq, ok := q.(*Queue)
	if !ok || rq == nil {
		return nil, false
	}
	return rq.b.client, true
}

type clock func() time.Time

func (c clock) Now() time.Time { return c() }
func (c clock) NowOrNil() *time.Time {
	t := c().UTC()
	return &t
}

type rawArgs struct {
	kind    string
	payload json.RawMessage
}

func (a rawArgs) Kind() string                 { return a.kind }
func (a rawArgs) MarshalJSON() ([]byte, error) { return a.payload, nil }

type backend struct {
	pool   *pgxpool.Pool
	owned  bool
	client *riverqueue.Client[pgx.Tx]
	o      options
	clock  func() time.Time
	jobs   string
	sched  string

	mu    sync.Mutex
	ready bool
}

func (b *backend) init(ctx context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ready {
		return nil
	}
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(migrateLockKey)); err != nil {
		return err
	}
	if !b.o.skipMigrations {
		m, err := rivermigrate.New(riverpgxv5.New(b.pool), &rivermigrate.Config{Schema: b.o.schema})
		if err != nil {
			return err
		}
		if _, err := m.MigrateTx(ctx, tx, rivermigrate.DirectionUp, nil); err != nil {
			return fmt.Errorf("quiver/river: migrate: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS `+b.sched+` (
		name text PRIMARY KEY,
		spec text NOT NULL,
		next_run bigint NOT NULL
	)`); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	b.ready = true
	return nil
}

func (b *backend) Enqueue(ctx context.Context, j quiver.Job, runAt time.Time) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	args, opts := b.insertArgs(j, runAt)
	_, err := b.client.Insert(ctx, args, opts)
	return err
}

func (b *backend) insertArgs(j quiver.Job, runAt time.Time) (rawArgs, *riverqueue.InsertOpts) {
	args := rawArgs{kind: j.Kind, payload: j.Payload}
	opts := &riverqueue.InsertOpts{Queue: b.o.queue, MaxAttempts: j.MaxAttempts}
	meta := map[string]string{}
	if !json.Valid(j.Payload) {
		enc, _ := json.Marshal(base64.StdEncoding.EncodeToString(j.Payload))
		args.payload = enc
		meta[encodingKey] = encodingBase64
	}
	if j.UniqueKey != "" {
		meta[uniqueMetaKey] = j.UniqueKey
	}
	if len(meta) > 0 {
		opts.Metadata, _ = json.Marshal(meta)
	}
	if runAt.After(b.clock()) {
		opts.ScheduledAt = runAt.UTC()
	}
	return args, opts
}

// EnqueueUnique implements quiver.UniqueBackend in a transaction of its own.
func (b *backend) EnqueueUnique(ctx context.Context, j quiver.Job, runAt time.Time) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := b.insertTx(ctx, tx, j, runAt); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// EnqueueTx implements quiver.TxBackend for a pgx.Tx.
func (b *backend) EnqueueTx(ctx context.Context, tx any, j quiver.Job, runAt time.Time) error {
	ptx, ok := tx.(pgx.Tx)
	if !ok {
		return fmt.Errorf("%w: quiver/river needs a pgx.Tx, got %T", quiver.ErrNoTx, tx)
	}
	if err := b.init(ctx); err != nil {
		return err
	}
	return b.insertTx(ctx, ptx, j, runAt)
}

// insertTx inserts j in tx. A unique key is checked under a transaction
// advisory lock on the key, so concurrent enqueues of one key serialize
// and the second sees the first once it commits.
func (b *backend) insertTx(ctx context.Context, tx pgx.Tx, j quiver.Job, runAt time.Time) error {
	if j.UniqueKey != "" {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, int32(migrateLockKey), b.o.queue+"|"+j.UniqueKey); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM `+b.jobs+`
			WHERE queue = $1 AND metadata->>'`+uniqueMetaKey+`' = $2
				AND state NOT IN ('completed', 'discarded', 'cancelled'))`, b.o.queue, j.UniqueKey).Scan(&exists); err != nil {
			return err
		}
		if exists {
			return nil
		}
	}
	args, opts := b.insertArgs(j, runAt)
	_, err := b.client.InsertTx(ctx, tx, args, opts)
	return err
}

func (b *backend) Claim(ctx context.Context, kinds []string, now time.Time, lease time.Duration) (quiver.Job, bool, error) {
	if err := b.init(ctx); err != nil {
		return quiver.Job{}, false, err
	}
	var (
		id       int64
		j        quiver.Job
		args     []byte
		encoding *string
	)
	err := b.pool.QueryRow(ctx, `WITH next AS (
			SELECT id FROM `+b.jobs+`
			WHERE queue = $1 AND kind = ANY($2::text[])
				AND ((state IN ('available', 'scheduled', 'retryable') AND scheduled_at <= $3)
					OR (state = 'running' AND attempted_at <= $4))
			ORDER BY priority, scheduled_at, id
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE `+b.jobs+` AS j SET state = 'running', attempt = j.attempt + 1, attempted_at = $3
		FROM next WHERE j.id = next.id
		RETURNING j.id, j.kind, j.args, j.metadata->>'`+encodingKey+`', j.attempt, j.max_attempts`,
		b.o.queue, kinds, now.UTC(), now.Add(-lease).UTC()).
		Scan(&id, &j.Kind, &args, &encoding, &j.Attempt, &j.MaxAttempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return quiver.Job{}, false, nil
	}
	if err != nil {
		return quiver.Job{}, false, err
	}
	j.ID = strconv.FormatInt(id, 10)
	j.Payload = args
	if encoding != nil && *encoding == encodingBase64 {
		var s string
		if err := json.Unmarshal(args, &s); err != nil {
			return quiver.Job{}, false, fmt.Errorf("quiver/river: job %d: %w", id, err)
		}
		if j.Payload, err = base64.StdEncoding.DecodeString(s); err != nil {
			return quiver.Job{}, false, fmt.Errorf("quiver/river: job %d: %w", id, err)
		}
	}
	return j, true, nil
}

func jobID(j quiver.Job) (int64, error) {
	id, err := strconv.ParseInt(j.ID, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("quiver/river: bad job id %q", j.ID)
	}
	return id, nil
}

func (b *backend) exec(ctx context.Context, sql string, j quiver.Job, args ...any) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	id, err := jobID(j)
	if err != nil {
		return err
	}
	_, err = b.pool.Exec(ctx, sql, append([]any{id, j.Attempt}, args...)...)
	return err
}

func (b *backend) Ack(ctx context.Context, j quiver.Job) error {
	return b.exec(ctx, `DELETE FROM `+b.jobs+` WHERE id = $1 AND attempt = $2 AND state = 'running'`, j)
}

// ExtendLease implements quiver.LeaseExtender: Claim treats a running job
// as lost once attempted_at is a lease old, so moving it to now renews it.
func (b *backend) ExtendLease(ctx context.Context, j quiver.Job, now time.Time, _ time.Duration) error {
	return b.exec(ctx, `UPDATE `+b.jobs+` SET attempted_at = $3
		WHERE id = $1 AND attempt = $2 AND state = 'running'`, j, now.UTC())
}

func (b *backend) Retry(ctx context.Context, j quiver.Job, at time.Time) error {
	return b.exec(ctx, `UPDATE `+b.jobs+` SET state = 'retryable', scheduled_at = $3
		WHERE id = $1 AND attempt = $2 AND state = 'running'`, j, at.UTC())
}

func (b *backend) Bury(ctx context.Context, j quiver.Job, reason string) error {
	now := b.clock().UTC()
	return b.exec(ctx, `UPDATE `+b.jobs+` SET state = 'discarded', finalized_at = $3,
			errors = array_append(errors, jsonb_build_object('at', $3::timestamptz, 'attempt', attempt, 'error', $4::text, 'trace', ''))
		WHERE id = $1 AND attempt = $2 AND state = 'running'`, j, now, reason)
}

func ns(t time.Time) int64 { return t.UnixNano() }

func (b *backend) RegisterSchedule(ctx context.Context, name, spec string, next time.Time) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	_, err := b.pool.Exec(ctx, `INSERT INTO `+b.sched+` AS s (name, spec, next_run) VALUES ($1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, next_run = excluded.next_run
		WHERE s.spec <> excluded.spec`, name, spec, ns(next))
	return err
}

func (b *backend) DueSchedules(ctx context.Context, now time.Time) ([]quiver.DueSchedule, error) {
	if err := b.init(ctx); err != nil {
		return nil, err
	}
	rows, err := b.pool.Query(ctx, `SELECT name, next_run FROM `+b.sched+` WHERE next_run <= $1`, ns(now))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quiver.DueSchedule
	for rows.Next() {
		var d quiver.DueSchedule
		var n int64
		if err := rows.Scan(&d.Name, &n); err != nil {
			return nil, err
		}
		d.Next = time.Unix(0, n).UTC()
		out = append(out, d)
	}
	return out, rows.Err()
}

func (b *backend) AdvanceSchedule(ctx context.Context, name string, from, to time.Time) (bool, error) {
	if err := b.init(ctx); err != nil {
		return false, err
	}
	tag, err := b.pool.Exec(ctx, `UPDATE `+b.sched+` SET next_run = $1 WHERE name = $2 AND next_run = $3`, ns(to), name, ns(from))
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
