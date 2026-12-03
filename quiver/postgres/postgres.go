// Package postgres is a native Postgres quiver.Driver on a pgx v5 pool.
// Workers claim with SELECT ... FOR UPDATE SKIP LOCKED and wake through
// LISTEN/NOTIFY, falling back to the queue's poll interval. It implements
// every optional capability: EnqueueTx inside a pgx.Tx, *sql.Tx, or
// *nock.Transaction; unique jobs; shared schedules; and the admin
// operations. Every time comes from the queue's clock.
package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Table names, in the schema given to WithSchema or on the search_path.
const (
	JobsTable      = "quiver_jobs"
	QueuesTable    = "quiver_queues"
	SchedulesTable = "quiver_schedules"
)

const migrateLockKey = 0x71756976 // "quiv"

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type options struct {
	schema      string
	autoMigrate bool
}

// Option configures New.
type Option func(*options)

// WithSchema puts the tables in an existing schema.
func WithSchema(name string) Option { return func(o *options) { o.schema = name } }

// WithoutAutoMigrate skips creating the tables on first use, for apps that
// run SchemaSQL in their own migrations or call Migrate.
func WithoutAutoMigrate() Option { return func(o *options) { o.autoMigrate = false } }

// Driver is a quiver.Driver stored in Postgres.
type Driver struct {
	pool                *pgxpool.Pool
	o                   options
	jobs, queues, sched string
	channel             string
	mu                  sync.Mutex
	ready               bool
}

var (
	_ quiver.Driver         = (*Driver)(nil)
	_ quiver.TxDriver       = (*Driver)(nil)
	_ quiver.UniqueDriver   = (*Driver)(nil)
	_ quiver.ScheduleDriver = (*Driver)(nil)
	_ quiver.AdminDriver    = (*Driver)(nil)
	_ quiver.Waker          = (*Driver)(nil)
)

// New returns a driver on pool. It does no I/O; the tables are created on
// first use unless WithoutAutoMigrate. The pool stays the caller's.
func New(pool *pgxpool.Pool, opts ...Option) (*Driver, error) {
	if pool == nil {
		return nil, errors.New("quiver/postgres: nil *pgxpool.Pool")
	}
	o := options{autoMigrate: true}
	for _, fn := range opts {
		fn(&o)
	}
	if o.schema != "" && !identRe.MatchString(o.schema) {
		return nil, fmt.Errorf("quiver/postgres: invalid schema %q", o.schema)
	}
	d := &Driver{pool: pool, o: o, channel: JobsTable}
	d.jobs, d.queues, d.sched = qualify(o.schema, JobsTable), qualify(o.schema, QueuesTable), qualify(o.schema, SchedulesTable)
	if o.schema != "" {
		d.channel = o.schema + "." + JobsTable
	}
	return d, nil
}

// NewQueue is quiver.New on a new Driver.
func NewQueue(pool *pgxpool.Pool, opts []Option, qopts ...quiver.Option) (quiver.Queue, error) {
	d, err := New(pool, opts...)
	if err != nil {
		return nil, err
	}
	return quiver.New(d, qopts...), nil
}

func qualify(schema, table string) string {
	if schema == "" {
		return table
	}
	return schema + "." + table
}

// Describe implements quiver.Describer.
func (d *Driver) Describe() quiver.Description {
	s := map[string]string{"jobs_table": d.jobs, "schedules_table": d.sched, "notify_channel": d.channel}
	return quiver.Description{Provider: "quiver.postgres", Settings: s}
}

func (d *Driver) q(s string) string {
	return strings.NewReplacer("{jobs}", d.jobs, "{queues}", d.queues, "{sched}", d.sched).Replace(s)
}

// SchemaSQL returns the DDL of the tables in the default schema, for
// apps that keep it in their own migrations. It is idempotent.
func SchemaSQL() string {
	d := &Driver{jobs: JobsTable, queues: QueuesTable, sched: SchedulesTable}
	return d.schemaSQL()
}

func (d *Driver) schemaSQL() string {
	idx := func(name string) string { return strings.ReplaceAll(d.jobs, ".", "_") + "_" + name }
	return d.q(`CREATE TABLE IF NOT EXISTS {jobs} (
	id text PRIMARY KEY,
	seq bigserial NOT NULL,
	kind text NOT NULL,
	queue text NOT NULL DEFAULT 'default',
	priority smallint NOT NULL DEFAULT 2,
	payload jsonb NOT NULL,
	state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'running', 'completed', 'failed', 'cancelled')),
	attempt integer NOT NULL DEFAULT 0,
	max_attempts integer NOT NULL,
	tags jsonb NOT NULL DEFAULT '[]',
	meta jsonb NOT NULL DEFAULT '{}',
	trace text NOT NULL DEFAULT '',
	unique_key text,
	unique_for_ns bigint NOT NULL DEFAULT 0,
	unique_until timestamptz,
	timeout_ns bigint NOT NULL DEFAULT 0,
	error text NOT NULL DEFAULT '',
	enqueued_at timestamptz NOT NULL,
	scheduled_at timestamptz NOT NULL,
	started_at timestamptz,
	completed_at timestamptz,
	lease text,
	lease_until timestamptz
);
CREATE INDEX IF NOT EXISTS ` + idx("due") + ` ON {jobs} (priority, scheduled_at, seq) WHERE state = 'pending';
CREATE INDEX IF NOT EXISTS ` + idx("leased") + ` ON {jobs} (lease_until) WHERE state = 'running';
CREATE UNIQUE INDEX IF NOT EXISTS ` + idx("unique_live") + ` ON {jobs} (unique_key) WHERE unique_key IS NOT NULL AND state IN ('pending', 'running');
CREATE INDEX IF NOT EXISTS ` + idx("unique_until") + ` ON {jobs} (unique_key, unique_until) WHERE unique_until IS NOT NULL;
CREATE INDEX IF NOT EXISTS ` + idx("finished") + ` ON {jobs} (completed_at) WHERE state IN ('completed', 'failed', 'cancelled');
CREATE TABLE IF NOT EXISTS {queues} (name text PRIMARY KEY, paused boolean NOT NULL DEFAULT false);
CREATE TABLE IF NOT EXISTS {sched} (name text PRIMARY KEY, spec text NOT NULL, next_run bigint NOT NULL);
`)
}

// Migrate creates the tables, under an advisory lock so replicas may all
// run it at startup.
func (d *Driver) Migrate(ctx context.Context) error {
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, migrateLockKey); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, d.schemaSQL())
		return err
	})
	if err != nil {
		return fmt.Errorf("quiver/postgres: migrate: %w", err)
	}
	d.mu.Lock()
	d.ready = true
	d.mu.Unlock()
	return nil
}

func (d *Driver) needsMigrate() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.ready && d.o.autoMigrate
}

func (d *Driver) init(ctx context.Context) error {
	if !d.needsMigrate() {
		return nil
	}
	return d.Migrate(ctx)
}

// initTx creates missing tables inside the caller's transaction, since the
// caller may hold the pool's last connection. It leaves d.ready unset
// because the transaction may still roll back.
func (d *Driver) initTx(ctx context.Context, ex executor) error {
	if !d.needsMigrate() {
		return nil
	}
	var exists bool
	if err := ex.queryRow(ctx, `SELECT to_regclass($1::text) IS NOT NULL`, d.jobs).Scan(&exists); err != nil {
		return fmt.Errorf("quiver/postgres: migrate: %w", err)
	}
	if exists {
		return nil
	}
	if _, err := ex.exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(migrateLockKey)); err != nil {
		return fmt.Errorf("quiver/postgres: migrate: %w", err)
	}
	if _, err := ex.exec(ctx, d.schemaSQL()); err != nil {
		return fmt.Errorf("quiver/postgres: migrate: %w", err)
	}
	return nil
}

// executor is what enqueue needs from a pool or a transaction.
type executor interface {
	exec(ctx context.Context, sql string, args ...any) (int64, error)
	queryRow(ctx context.Context, sql string, args ...any) interface{ Scan(...any) error }
}

type pgxExec struct {
	db interface {
		Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
		QueryRow(context.Context, string, ...any) pgx.Row
	}
}

func (p pgxExec) exec(ctx context.Context, sql string, args ...any) (int64, error) {
	tag, err := p.db.Exec(ctx, sql, args...)
	return tag.RowsAffected(), err
}

func (p pgxExec) queryRow(ctx context.Context, sql string, args ...any) interface{ Scan(...any) error } {
	return p.db.QueryRow(ctx, sql, args...)
}

type sqlExec struct{ tx *sql.Tx }

func (s sqlExec) exec(ctx context.Context, q string, args ...any) (int64, error) {
	res, err := s.tx.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (s sqlExec) queryRow(ctx context.Context, q string, args ...any) interface{ Scan(...any) error } {
	return s.tx.QueryRowContext(ctx, q, args...)
}

const insertCols = `(id, kind, queue, priority, payload, max_attempts, tags, meta, trace, unique_key, unique_until, timeout_ns, enqueued_at, scheduled_at, unique_for_ns)`
const nInsertCols = 15

func insertArgs(j *quiver.RawJob) ([]any, error) {
	tags := j.Tags
	if tags == nil {
		tags = []string{}
	}
	tb, err := json.Marshal(tags)
	if err != nil {
		return nil, err
	}
	mb := []byte("{}")
	if len(j.Meta) > 0 {
		if mb, err = json.Marshal(j.Meta); err != nil {
			return nil, err
		}
	}
	var unique, until any
	if j.UniqueKey != "" {
		unique = j.UniqueKey
	}
	if !j.UniqueUntil.IsZero() {
		until = j.UniqueUntil
	}
	return []any{j.ID, j.Kind, j.Queue, j.Priority, string(j.Payload), j.MaxAttempts, string(tb), string(mb), j.Trace,
		unique, until, int64(j.Timeout), j.EnqueuedAt, j.ScheduledAt, int64(j.UniqueFor)}, nil
}

func placeholders(row, n int) string {
	var b strings.Builder
	b.WriteString("(")
	for i := range n {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString("$" + strconv.Itoa(row*n+i+1))
		switch i {
		case 4, 6, 7:
			b.WriteString("::jsonb")
		case 10:
			b.WriteString("::timestamptz")
		}
	}
	b.WriteString(")")
	return b.String()
}

// insert stores jobs in one statement and notifies their queues; the
// notification is delivered when the surrounding transaction commits.
func (d *Driver) insert(ctx context.Context, ex executor, jobs []*quiver.RawJob) error {
	var args []any
	var rows []string
	for i, j := range jobs {
		a, err := insertArgs(j)
		if err != nil {
			return err
		}
		args = append(args, a...)
		rows = append(rows, placeholders(i, nInsertCols))
	}
	chanArg := "$" + strconv.Itoa(len(args)+1)
	args = append(args, d.channel)
	_, err := ex.exec(ctx, d.q(`WITH ins AS (INSERT INTO {jobs} `+insertCols+` VALUES `+strings.Join(rows, ", ")+` RETURNING queue)
		SELECT pg_notify(`+chanArg+`, queue) FROM (SELECT DISTINCT queue FROM ins) q`), args...)
	return err
}

// maxBatch keeps a multi-row insert under Postgres's 65535 parameters.
const maxBatch = 4000

// Enqueue implements quiver.Driver.
func (d *Driver) Enqueue(ctx context.Context, j *quiver.RawJob) error {
	return d.EnqueueBatch(ctx, []*quiver.RawJob{j})
}

// EnqueueBatch implements quiver.Driver with multi-row inserts in one
// transaction.
func (d *Driver) EnqueueBatch(ctx context.Context, jobs []*quiver.RawJob) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	if len(jobs) <= maxBatch {
		return d.insert(ctx, pgxExec{d.pool}, jobs)
	}
	return pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		for start := 0; start < len(jobs); start += maxBatch {
			if err := d.insert(ctx, pgxExec{tx}, jobs[start:min(start+maxBatch, len(jobs))]); err != nil {
				return err
			}
		}
		return nil
	})
}

// unique stores j unless its key is held; it must run in a transaction.
// The advisory lock serializes enqueues of one key until commit.
func (d *Driver) unique(ctx context.Context, ex executor, j *quiver.RawJob) (bool, error) {
	if _, err := ex.exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, $2))`, j.UniqueKey, int64(migrateLockKey)); err != nil {
		return false, err
	}
	var id string
	err := ex.queryRow(ctx, d.q(`SELECT id FROM {jobs} WHERE unique_key = $1 AND (state IN ('pending', 'running') OR unique_until > $2)
		ORDER BY seq DESC LIMIT 1`), j.UniqueKey, j.EnqueuedAt).Scan(&id)
	switch {
	case err == nil:
		j.ID = id
		return true, nil
	case !errors.Is(err, pgx.ErrNoRows) && !errors.Is(err, sql.ErrNoRows):
		return false, err
	}
	return false, d.insert(ctx, ex, []*quiver.RawJob{j})
}

// EnqueueUnique implements quiver.UniqueDriver.
func (d *Driver) EnqueueUnique(ctx context.Context, j *quiver.RawJob) (bool, error) {
	if err := d.init(ctx); err != nil {
		return false, err
	}
	var dup bool
	err := pgx.BeginFunc(ctx, d.pool, func(tx pgx.Tx) error {
		var err error
		dup, err = d.unique(ctx, pgxExec{tx}, j)
		return err
	})
	return dup, err
}

// EnqueueTx implements quiver.TxDriver for a pgx.Tx, a *sql.Tx on a pgx
// stdlib connection, or a value with StdTx() *sql.Tx such as a
// *nock.Transaction.
func (d *Driver) EnqueueTx(ctx context.Context, tx any, j *quiver.RawJob) error {
	var ex executor
	if ptx, ok := tx.(pgx.Tx); ok {
		ex = pgxExec{ptx}
	} else if stx, ok := quiver.StdTx(tx); ok {
		ex = sqlExec{stx}
	} else {
		return quiver.ErrNoTx
	}
	if err := d.initTx(ctx, ex); err != nil {
		return err
	}
	if j.UniqueKey != "" {
		_, err := d.unique(ctx, ex, j)
		return err
	}
	return d.insert(ctx, ex, []*quiver.RawJob{j})
}

const jobColumns = `id, kind, queue, priority, payload, state, attempt, max_attempts, tags, meta, trace,
	COALESCE(unique_key, ''), unique_for_ns, unique_until, timeout_ns, error, enqueued_at, scheduled_at, started_at, completed_at, COALESCE(lease, '')`

func scanJob(row pgx.Row) (*quiver.RawJob, error) {
	var j quiver.RawJob
	var payload, tags, meta []byte
	var state string
	var priority int16
	var timeout, uniqueFor int64
	var until, started, completed *time.Time
	if err := row.Scan(&j.ID, &j.Kind, &j.Queue, &priority, &payload, &state, &j.Attempt, &j.MaxAttempts, &tags, &meta, &j.Trace,
		&j.UniqueKey, &uniqueFor, &until, &timeout, &j.Error, &j.EnqueuedAt, &j.ScheduledAt, &started, &completed, &j.Lease); err != nil {
		return nil, err
	}
	j.Priority, j.Payload, j.State, j.Timeout = int(priority), payload, quiver.JobState(state), time.Duration(timeout)
	j.UniqueFor = time.Duration(uniqueFor)
	if err := json.Unmarshal(tags, &j.Tags); err != nil {
		return nil, err
	}
	if len(j.Tags) == 0 {
		j.Tags = nil
	}
	if err := json.Unmarshal(meta, &j.Meta); err != nil {
		return nil, err
	}
	if len(j.Meta) == 0 {
		j.Meta = nil
	}
	for _, p := range []struct {
		src *time.Time
		dst *time.Time
	}{{until, &j.UniqueUntil}, {started, &j.StartedAt}, {completed, &j.CompletedAt}} {
		if p.src != nil {
			*p.dst = p.src.UTC()
		}
	}
	j.EnqueuedAt, j.ScheduledAt = j.EnqueuedAt.UTC(), j.ScheduledAt.UTC()
	return &j, nil
}

// Claim implements quiver.Driver.
func (d *Driver) Claim(ctx context.Context, req quiver.ClaimRequest) (*quiver.RawJob, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	if len(req.Kinds) == 0 {
		return nil, nil
	}
	args := []any{req.Now, quiver.NewID(), req.LeaseUntil, req.Kinds}
	where := ``
	if len(req.Queues) > 0 {
		where = ` AND queue = ANY($5)`
		args = append(args, req.Queues)
	}
	row := d.pool.QueryRow(ctx, d.q(`UPDATE {jobs} SET state = 'running', attempt = attempt + 1, started_at = $1, lease = $2, lease_until = $3
		WHERE id = (SELECT id FROM {jobs} j
			WHERE ((state = 'pending' AND scheduled_at <= $1) OR (state = 'running' AND lease_until <= $1))
				AND kind = ANY($4)`+where+`
				AND NOT EXISTS (SELECT 1 FROM {queues} p WHERE p.name = j.queue AND p.paused)
			ORDER BY priority, scheduled_at, seq LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING `+jobColumns), args...)
	j, err := scanJob(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

func (d *Driver) leased(ctx context.Context, j *quiver.RawJob, set string, args ...any) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	n := len(args)
	_, err := d.pool.Exec(ctx, d.q(`UPDATE {jobs} SET `+set+` WHERE id = $`+strconv.Itoa(n+1)+` AND lease = $`+strconv.Itoa(n+2)+` AND state = 'running'`),
		append(args, j.ID, j.Lease)...)
	return err
}

// Ack implements quiver.Driver.
func (d *Driver) Ack(ctx context.Context, j *quiver.RawJob, now time.Time) error {
	return d.leased(ctx, j, `state = 'completed', completed_at = $1, lease = NULL, lease_until = NULL,
		unique_until = CASE WHEN unique_for_ns > 0 THEN $1::timestamptz + (unique_for_ns / 1000) * interval '1 microsecond' ELSE unique_until END`, now)
}

// Retry implements quiver.Driver.
func (d *Driver) Retry(ctx context.Context, j *quiver.RawJob, at time.Time, reason string) error {
	return d.leased(ctx, j, `state = 'pending', scheduled_at = $1, error = $2, lease = NULL, lease_until = NULL`, at, reason)
}

// Snooze implements quiver.Driver.
func (d *Driver) Snooze(ctx context.Context, j *quiver.RawJob, at time.Time) error {
	return d.leased(ctx, j, `state = 'pending', scheduled_at = $1, attempt = GREATEST(attempt - 1, 0), lease = NULL, lease_until = NULL`, at)
}

// Bury implements quiver.Driver.
func (d *Driver) Bury(ctx context.Context, j *quiver.RawJob, now time.Time, reason string) error {
	return d.leased(ctx, j, `state = 'failed', completed_at = $1, error = $2, lease = NULL, lease_until = NULL`, now, reason)
}

// ExtendLease implements quiver.Driver.
func (d *Driver) ExtendLease(ctx context.Context, j *quiver.RawJob, until time.Time) error {
	return d.leased(ctx, j, `lease_until = $1`, until)
}

// Wake implements quiver.Waker with LISTEN on a connection of its own.
func (d *Driver) Wake(ctx context.Context, fn func(queue string)) error {
	conn, err := d.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	if _, err := conn.Exec(ctx, `LISTEN `+pgx.Identifier{d.channel}.Sanitize()); err != nil {
		return err
	}
	for {
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			if ctx.Err() != nil {
				conn.Conn().Close(context.Background())
				return nil
			}
			return err
		}
		fn(n.Payload)
	}
}

func ns(t time.Time) int64 { return t.UnixNano() }

// RegisterSchedule implements quiver.ScheduleDriver.
func (d *Driver) RegisterSchedule(ctx context.Context, name, spec string, next time.Time) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	_, err := d.pool.Exec(ctx, d.q(`INSERT INTO {sched} AS s (name, spec, next_run) VALUES ($1, $2, $3)
		ON CONFLICT (name) DO UPDATE SET spec = excluded.spec, next_run = excluded.next_run
		WHERE s.spec <> excluded.spec`), name, spec, ns(next))
	return err
}

func (d *Driver) schedules(ctx context.Context, query string, args ...any) ([]quiver.DueSchedule, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, d.q(query), args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (quiver.DueSchedule, error) {
		var s quiver.DueSchedule
		var n int64
		err := r.Scan(&s.Name, &n)
		s.Next = time.Unix(0, n).UTC()
		return s, err
	})
}

// DueSchedules implements quiver.ScheduleDriver.
func (d *Driver) DueSchedules(ctx context.Context, now time.Time) ([]quiver.DueSchedule, error) {
	return d.schedules(ctx, `SELECT name, next_run FROM {sched} WHERE next_run <= $1`, ns(now))
}

// ListSchedules implements quiver.ScheduleDriver.
func (d *Driver) ListSchedules(ctx context.Context) ([]quiver.DueSchedule, error) {
	return d.schedules(ctx, `SELECT name, next_run FROM {sched} ORDER BY name`)
}

// AdvanceSchedule implements quiver.ScheduleDriver.
func (d *Driver) AdvanceSchedule(ctx context.Context, name string, from, to time.Time) (bool, error) {
	if err := d.init(ctx); err != nil {
		return false, err
	}
	tag, err := d.pool.Exec(ctx, d.q(`UPDATE {sched} SET next_run = $1 WHERE name = $2 AND next_run = $3`), ns(to), name, ns(from))
	return tag.RowsAffected() == 1, err
}

func filterWhere(f quiver.JobFilter) (string, []any) {
	where, args := `TRUE`, []any{}
	for _, c := range []struct{ col, v string }{{"state", string(f.State)}, {"kind", f.Kind}, {"queue", f.Queue}} {
		if c.v != "" {
			args = append(args, c.v)
			where += ` AND ` + c.col + ` = $` + strconv.Itoa(len(args))
		}
	}
	return where, args
}

// ListJobs implements quiver.AdminDriver.
func (d *Driver) ListJobs(ctx context.Context, f quiver.JobFilter) ([]*quiver.RawJob, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	where, args := filterWhere(f)
	query := `SELECT ` + jobColumns + ` FROM {jobs} WHERE ` + where + ` ORDER BY seq DESC`
	if f.Limit > 0 {
		args = append(args, f.Limit)
		query += ` LIMIT $` + strconv.Itoa(len(args))
	}
	rows, err := d.pool.Query(ctx, d.q(query), args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (*quiver.RawJob, error) { return scanJob(r) })
}

// GetJob implements quiver.AdminDriver.
func (d *Driver) GetJob(ctx context.Context, id string) (*quiver.RawJob, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	j, err := scanJob(d.pool.QueryRow(ctx, d.q(`SELECT `+jobColumns+` FROM {jobs} WHERE id = $1`), id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, quiver.ErrJobNotFound
	}
	return j, err
}

func (d *Driver) affected(ctx context.Context, query string, args ...any) (int, error) {
	if err := d.init(ctx); err != nil {
		return 0, err
	}
	tag, err := d.pool.Exec(ctx, d.q(query), args...)
	return int(tag.RowsAffected()), err
}

func found(n int, err error) error {
	if err == nil && n == 0 {
		return quiver.ErrJobNotFound
	}
	return err
}

// RetryJob implements quiver.AdminDriver.
func (d *Driver) RetryJob(ctx context.Context, id string, at time.Time) error {
	return found(d.affected(ctx, `WITH r AS (UPDATE {jobs} SET state = 'pending', attempt = 0, error = '', scheduled_at = $1,
		completed_at = NULL, seq = nextval(pg_get_serial_sequence('{jobs}', 'seq'))
		WHERE id = $2 AND state IN ('failed', 'cancelled') RETURNING queue)
		SELECT pg_notify($3, queue) FROM r`, at, id, d.channel))
}

// CancelJob implements quiver.AdminDriver.
func (d *Driver) CancelJob(ctx context.Context, id string, now time.Time) error {
	return found(d.affected(ctx, `UPDATE {jobs} SET state = 'cancelled', completed_at = $1, lease = NULL, lease_until = NULL
		WHERE id = $2 AND state IN ('pending', 'running')`, now, id))
}

// DeleteJob implements quiver.AdminDriver.
func (d *Driver) DeleteJob(ctx context.Context, id string) error {
	return found(d.affected(ctx, `DELETE FROM {jobs} WHERE id = $1`, id))
}

// Purge implements quiver.AdminDriver.
func (d *Driver) Purge(ctx context.Context, f quiver.JobFilter) (int, error) {
	where, args := filterWhere(f)
	return d.affected(ctx, `DELETE FROM {jobs} WHERE state <> 'running' AND `+where, args...)
}

// Prune implements quiver.AdminDriver.
func (d *Driver) Prune(ctx context.Context, before time.Time) (int, error) {
	return d.affected(ctx, `DELETE FROM {jobs} WHERE state IN ('completed', 'failed', 'cancelled') AND completed_at < $1`, before)
}

// PauseQueue implements quiver.AdminDriver.
func (d *Driver) PauseQueue(ctx context.Context, name string) error {
	_, err := d.affected(ctx, `INSERT INTO {queues} (name, paused) VALUES ($1, true) ON CONFLICT (name) DO UPDATE SET paused = true`, name)
	return err
}

// ResumeQueue implements quiver.AdminDriver.
func (d *Driver) ResumeQueue(ctx context.Context, name string) error {
	_, err := d.affected(ctx, `WITH r AS (UPDATE {queues} SET paused = false WHERE name = $1 RETURNING name)
		SELECT pg_notify($2, name) FROM r`, name, d.channel)
	return err
}

// QueueStats implements quiver.AdminDriver.
func (d *Driver) QueueStats(ctx context.Context) ([]quiver.QueueStats, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	rows, err := d.pool.Query(ctx, d.q(`SELECT q.name, COALESCE(p.paused, false), j.state, COUNT(j.id) FROM
		(SELECT DISTINCT queue AS name FROM {jobs} UNION SELECT name FROM {queues} WHERE paused) q
		LEFT JOIN {queues} p ON p.name = q.name
		LEFT JOIN {jobs} j ON j.queue = q.name
		GROUP BY q.name, p.paused, j.state ORDER BY q.name`))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quiver.QueueStats
	for rows.Next() {
		var name string
		var paused bool
		var state *string
		var n int
		if err := rows.Scan(&name, &paused, &state, &n); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, quiver.QueueStats{Name: name, Paused: paused, Counts: map[quiver.JobState]int{}})
		}
		if state != nil {
			out[len(out)-1].Counts[quiver.JobState(*state)] = n
		}
	}
	return out, rows.Err()
}
