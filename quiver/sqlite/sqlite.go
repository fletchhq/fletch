// Package sqlite is a SQLite-backed quiver.Driver over an app-supplied
// *sql.DB. It follows goqite's design, a single table claimed with one
// UPDATE ... RETURNING, but keeps every time decision in Go so queues run on
// a virtual clock in tests. It needs a pure-Go SQLite driver such as
// modernc.org/sqlite registered by the app; this package imports no driver.
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Table names. Change them with NewWithTables.
const (
	DefaultJobsTable      = "quiver_jobs"
	DefaultSchedulesTable = "quiver_schedules"
)

// Driver is a quiver.Driver with every optional capability, stored in
// SQLite. Tables are created on first use.
type Driver struct {
	db              *sql.DB
	jobs, sched, qs string
	initErr         error
	mu              sync.Mutex
	ready           bool
}

var (
	_ quiver.Driver         = (*Driver)(nil)
	_ quiver.TxDriver       = (*Driver)(nil)
	_ quiver.UniqueDriver   = (*Driver)(nil)
	_ quiver.ScheduleDriver = (*Driver)(nil)
	_ quiver.AdminDriver    = (*Driver)(nil)
)

// New returns a queue stored in db.
func New(db *sql.DB, opts ...quiver.Option) quiver.Queue {
	return quiver.New(NewDriver(db), opts...)
}

// NewWithTables is New with custom job and schedule table names.
func NewWithTables(db *sql.DB, jobs, schedules string, opts ...quiver.Option) quiver.Queue {
	return quiver.New(NewDriverWithTables(db, jobs, schedules), opts...)
}

// NewDriver returns a driver on db with the default tables. It does no I/O.
func NewDriver(db *sql.DB) *Driver {
	return NewDriverWithTables(db, DefaultJobsTable, DefaultSchedulesTable)
}

// NewDriverWithTables is NewDriver with custom table names. Paused queues
// are kept in <jobs>_queues.
func NewDriverWithTables(db *sql.DB, jobs, schedules string) *Driver {
	d := &Driver{db: db, jobs: jobs, sched: schedules, qs: jobs + "_queues"}
	switch {
	case db == nil:
		d.initErr = errors.New("quiver/sqlite: nil *sql.DB")
	case !identRe.MatchString(jobs) || !identRe.MatchString(schedules):
		d.initErr = fmt.Errorf("quiver/sqlite: invalid table names %q, %q", jobs, schedules)
	}
	return d
}

// Describe implements quiver.Describer.
func (d *Driver) Describe() quiver.Description {
	return quiver.Description{Provider: "quiver.sqlite", Settings: map[string]string{"jobs_table": d.jobs, "schedules_table": d.sched}}
}

func (d *Driver) q(s string) string {
	return strings.NewReplacer("{jobs}", d.jobs, "{sched}", d.sched, "{queues}", d.qs).Replace(s)
}

const jobColumns = `id, seq, kind, queue, priority, payload, state, attempt, max_attempts, tags, meta, trace,
	unique_key, unique_for_ns, unique_until, timeout_ns, error, enqueued_at, scheduled_at, started_at, completed_at, lease`

// schemaStatements create the jobs, paused-queues, and schedules tables;
// {jobs}, {queues}, and {sched} stand for the table names.
var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS {jobs} (
		id TEXT PRIMARY KEY,
		seq INTEGER NOT NULL,
		kind TEXT NOT NULL,
		queue TEXT NOT NULL DEFAULT 'default',
		priority INTEGER NOT NULL DEFAULT 2,
		payload BLOB NOT NULL,
		state TEXT NOT NULL DEFAULT 'pending',
		attempt INTEGER NOT NULL DEFAULT 0,
		max_attempts INTEGER NOT NULL,
		tags TEXT NOT NULL DEFAULT '[]',
		meta TEXT NOT NULL DEFAULT '{}',
		trace TEXT NOT NULL DEFAULT '',
		unique_key TEXT NOT NULL DEFAULT '',
		unique_for_ns INTEGER NOT NULL DEFAULT 0,
		unique_until INTEGER NOT NULL DEFAULT 0,
		timeout_ns INTEGER NOT NULL DEFAULT 0,
		error TEXT NOT NULL DEFAULT '',
		enqueued_at INTEGER NOT NULL DEFAULT 0,
		scheduled_at INTEGER NOT NULL,
		started_at INTEGER NOT NULL DEFAULT 0,
		completed_at INTEGER NOT NULL DEFAULT 0,
		lease TEXT NOT NULL DEFAULT '',
		lease_until INTEGER NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS {jobs}_due ON {jobs} (state, priority, scheduled_at, seq)`,
	`CREATE INDEX IF NOT EXISTS {jobs}_unique ON {jobs} (unique_key) WHERE unique_key <> ''`,
	`CREATE TABLE IF NOT EXISTS {queues} (name TEXT PRIMARY KEY, paused INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS {sched} (name TEXT PRIMARY KEY, spec TEXT NOT NULL, next_run INTEGER NOT NULL)`,
}

// SchemaSQL returns the DDL of the default tables, for an app that runs it
// in its own migrations. A driver also creates them on first use, and
// Migrate does so on demand.
func SchemaSQL() string {
	d := NewDriver(nil)
	var b strings.Builder
	for _, stmt := range schemaStatements {
		b.WriteString(d.q(stmt))
		b.WriteString(";\n")
	}
	return b.String()
}

func (d *Driver) init(ctx context.Context) error {
	if d.initErr != nil {
		return d.initErr
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ready {
		return nil
	}
	if err := d.migrateV1(ctx); err != nil {
		return fmt.Errorf("quiver/sqlite: upgrade %s: %w", d.jobs, err)
	}
	for _, stmt := range schemaStatements {
		if _, err := d.db.ExecContext(ctx, d.q(stmt)); err != nil {
			return err
		}
	}
	d.ready = true
	return nil
}

// migrateV1 renames a v1 jobs table (dead, visible_at) to <jobs>_v1 and
// copies its jobs into the v2 table.
func (d *Driver) migrateV1(ctx context.Context) error {
	var n int
	err := d.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = 'visible_at'`, d.jobs).Scan(&n)
	if err != nil || n == 0 {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS {jobs}_visible`,
		`ALTER TABLE {jobs} RENAME TO {jobs}_v1`,
		`CREATE TABLE {jobs} (
			id TEXT PRIMARY KEY, seq INTEGER NOT NULL, kind TEXT NOT NULL, queue TEXT NOT NULL DEFAULT 'default',
			priority INTEGER NOT NULL DEFAULT 2, payload BLOB NOT NULL, state TEXT NOT NULL DEFAULT 'pending',
			attempt INTEGER NOT NULL DEFAULT 0, max_attempts INTEGER NOT NULL, tags TEXT NOT NULL DEFAULT '[]',
			meta TEXT NOT NULL DEFAULT '{}', trace TEXT NOT NULL DEFAULT '', unique_key TEXT NOT NULL DEFAULT '',
			unique_for_ns INTEGER NOT NULL DEFAULT 0, unique_until INTEGER NOT NULL DEFAULT 0, timeout_ns INTEGER NOT NULL DEFAULT 0, error TEXT NOT NULL DEFAULT '',
			enqueued_at INTEGER NOT NULL DEFAULT 0, scheduled_at INTEGER NOT NULL, started_at INTEGER NOT NULL DEFAULT 0,
			completed_at INTEGER NOT NULL DEFAULT 0, lease TEXT NOT NULL DEFAULT '', lease_until INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO {jobs} (id, seq, kind, payload, state, attempt, max_attempts, error, scheduled_at, completed_at)
			SELECT id, seq, kind, CASE WHEN json_valid(payload) THEN payload ELSE json_quote(CAST(payload AS TEXT)) END,
				CASE WHEN dead <> 0 THEN 'failed' ELSE 'pending' END, attempt, max_attempts, error, visible_at,
				CASE WHEN dead <> 0 THEN visible_at ELSE 0 END
			FROM {jobs}_v1`,
	} {
		if _, err := tx.ExecContext(ctx, d.q(stmt)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func ns(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromNS(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func insertArgs(j *quiver.RawJob) ([]any, error) {
	tags, err := json.Marshal(nonNil(j.Tags))
	if err != nil {
		return nil, err
	}
	meta, err := json.Marshal(j.Meta)
	if err != nil {
		return nil, err
	}
	if j.Meta == nil {
		meta = []byte("{}")
	}
	return []any{j.ID, j.Kind, j.Queue, j.Priority, []byte(j.Payload), j.MaxAttempts, string(tags), string(meta), j.Trace,
		j.UniqueKey, int64(j.UniqueFor), ns(j.UniqueUntil), int64(j.Timeout), ns(j.EnqueuedAt), ns(j.ScheduledAt)}, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

const insertCols = `(id, seq, kind, queue, priority, payload, max_attempts, tags, meta, trace, unique_key, unique_for_ns, unique_until, timeout_ns, enqueued_at, scheduled_at)`
const insertVals = `?, COALESCE((SELECT MAX(seq) FROM {jobs}), 0) + 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?`

func (d *Driver) insert(ctx context.Context, ex execer, j *quiver.RawJob) (bool, error) {
	args, err := insertArgs(j)
	if err != nil {
		return false, err
	}
	if j.UniqueKey == "" {
		_, err := ex.ExecContext(ctx, d.q(`INSERT INTO {jobs} `+insertCols+` VALUES (`+insertVals+`)`), args...)
		return false, err
	}
	res, err := ex.ExecContext(ctx, d.q(`INSERT INTO {jobs} `+insertCols+` SELECT `+insertVals+`
		WHERE NOT EXISTS (SELECT 1 FROM {jobs} WHERE unique_key = ? AND (state IN ('pending', 'running') OR unique_until > ?))`),
		append(args, j.UniqueKey, ns(j.EnqueuedAt))...)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 1 {
		return false, err
	}
	err = ex.QueryRowContext(ctx, d.q(`SELECT id FROM {jobs} WHERE unique_key = ? AND (state IN ('pending', 'running') OR unique_until > ?)
		ORDER BY seq DESC LIMIT 1`), j.UniqueKey, ns(j.EnqueuedAt)).Scan(&j.ID)
	return true, err
}

// Enqueue implements quiver.Driver.
func (d *Driver) Enqueue(ctx context.Context, j *quiver.RawJob) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	_, err := d.insert(ctx, d.db, j)
	return err
}

// EnqueueBatch implements quiver.Driver in one transaction.
func (d *Driver) EnqueueBatch(ctx context.Context, jobs []*quiver.RawJob) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, j := range jobs {
		if _, err := d.insert(ctx, tx, j); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// EnqueueUnique implements quiver.UniqueDriver.
func (d *Driver) EnqueueUnique(ctx context.Context, j *quiver.RawJob) (bool, error) {
	if err := d.init(ctx); err != nil {
		return false, err
	}
	return d.insert(ctx, d.db, j)
}

// EnqueueTx implements quiver.TxDriver for a *sql.Tx on the same database,
// or a value with StdTx() *sql.Tx such as a *nock.Transaction. The tables
// must exist already; Migrate creates them.
func (d *Driver) EnqueueTx(ctx context.Context, tx any, j *quiver.RawJob) error {
	stx, ok := quiver.StdTx(tx)
	if !ok {
		return quiver.ErrNoTx
	}
	if d.initErr != nil {
		return d.initErr
	}
	_, err := d.insert(ctx, stx, j)
	if err != nil && strings.Contains(err.Error(), "no such table: "+d.jobs) {
		return fmt.Errorf("%s table not found: call Driver.Migrate(ctx) or start the app before calling EnqueueTx: %w", d.jobs, err)
	}
	return err
}

// Migrate creates the tables now instead of on first use.
func (d *Driver) Migrate(ctx context.Context) error { return d.init(ctx) }

type scanner interface{ Scan(dest ...any) error }

func scanJob(s scanner) (*quiver.RawJob, error) {
	var j quiver.RawJob
	var seq, uniqueFor, uniqueUntil, timeout, enq, sched, started, completed int64
	var payload []byte
	var tags, meta, state string
	if err := s.Scan(&j.ID, &seq, &j.Kind, &j.Queue, &j.Priority, &payload, &state, &j.Attempt, &j.MaxAttempts, &tags, &meta,
		&j.Trace, &j.UniqueKey, &uniqueFor, &uniqueUntil, &timeout, &j.Error, &enq, &sched, &started, &completed, &j.Lease); err != nil {
		return nil, err
	}
	j.Payload, j.State = payload, quiver.JobState(state)
	if err := json.Unmarshal([]byte(tags), &j.Tags); err != nil {
		return nil, err
	}
	if len(j.Tags) == 0 {
		j.Tags = nil
	}
	if err := json.Unmarshal([]byte(meta), &j.Meta); err != nil {
		return nil, err
	}
	if len(j.Meta) == 0 {
		j.Meta = nil
	}
	j.UniqueFor, j.UniqueUntil, j.Timeout = time.Duration(uniqueFor), fromNS(uniqueUntil), time.Duration(timeout)
	j.EnqueuedAt, j.ScheduledAt, j.StartedAt, j.CompletedAt = fromNS(enq), fromNS(sched), fromNS(started), fromNS(completed)
	return &j, nil
}

func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

// Claim implements quiver.Driver.
func (d *Driver) Claim(ctx context.Context, req quiver.ClaimRequest) (*quiver.RawJob, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	if len(req.Kinds) == 0 {
		return nil, nil
	}
	now := ns(req.Now)
	args := []any{now, quiver.NewID(), ns(req.LeaseUntil), now, now}
	where := `kind IN (` + marks(len(req.Kinds)) + `)`
	for _, k := range req.Kinds {
		args = append(args, k)
	}
	if len(req.Queues) > 0 {
		where += ` AND queue IN (` + marks(len(req.Queues)) + `)`
		for _, q := range req.Queues {
			args = append(args, q)
		}
	}
	row := d.db.QueryRowContext(ctx, d.q(`UPDATE {jobs} SET state = 'running', attempt = attempt + 1, started_at = ?, lease = ?, lease_until = ?
		WHERE id = (SELECT id FROM {jobs}
			WHERE ((state = 'pending' AND scheduled_at <= ?) OR (state = 'running' AND lease_until <= ?)) AND `+where+`
				AND queue NOT IN (SELECT name FROM {queues} WHERE paused <> 0)
			ORDER BY priority, scheduled_at, seq LIMIT 1)
		RETURNING `+jobColumns), args...)
	j, err := scanJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return j, err
}

func (d *Driver) leased(ctx context.Context, j *quiver.RawJob, set string, args ...any) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	_, err := d.db.ExecContext(ctx, d.q(`UPDATE {jobs} SET `+set+` WHERE id = ? AND lease = ? AND state = 'running'`),
		append(args, j.ID, j.Lease)...)
	return err
}

// Ack implements quiver.Driver.
func (d *Driver) Ack(ctx context.Context, j *quiver.RawJob, now time.Time) error {
	return d.leased(ctx, j, `state = 'completed', completed_at = ?, lease = '',
		unique_until = CASE WHEN unique_for_ns > 0 THEN ? + unique_for_ns ELSE unique_until END`, ns(now), ns(now))
}

// Retry implements quiver.Driver.
func (d *Driver) Retry(ctx context.Context, j *quiver.RawJob, at time.Time, reason string) error {
	return d.leased(ctx, j, `state = 'pending', scheduled_at = ?, error = ?, lease = ''`, ns(at), reason)
}

// Snooze implements quiver.Driver.
func (d *Driver) Snooze(ctx context.Context, j *quiver.RawJob, at time.Time) error {
	return d.leased(ctx, j, `state = 'pending', scheduled_at = ?, attempt = MAX(attempt - 1, 0), lease = ''`, ns(at))
}

// Bury implements quiver.Driver.
func (d *Driver) Bury(ctx context.Context, j *quiver.RawJob, now time.Time, reason string) error {
	return d.leased(ctx, j, `state = 'failed', completed_at = ?, error = ?, lease = ''`, ns(now), reason)
}

// ExtendLease implements quiver.Driver.
func (d *Driver) ExtendLease(ctx context.Context, j *quiver.RawJob, until time.Time) error {
	return d.leased(ctx, j, `lease_until = ?`, ns(until))
}

// RegisterSchedule implements quiver.ScheduleDriver.
func (d *Driver) RegisterSchedule(ctx context.Context, name, spec string, next time.Time) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	_, err := d.db.ExecContext(ctx, d.q(`INSERT INTO {sched} (name, spec, next_run) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET spec = excluded.spec, next_run = excluded.next_run
		WHERE {sched}.spec <> excluded.spec`), name, spec, ns(next))
	return err
}

func (d *Driver) schedules(ctx context.Context, query string, args ...any) ([]quiver.DueSchedule, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	rows, err := d.db.QueryContext(ctx, d.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quiver.DueSchedule
	for rows.Next() {
		var s quiver.DueSchedule
		var n int64
		if err := rows.Scan(&s.Name, &n); err != nil {
			return nil, err
		}
		s.Next = time.Unix(0, n).UTC()
		out = append(out, s)
	}
	return out, rows.Err()
}

// DueSchedules implements quiver.ScheduleDriver.
func (d *Driver) DueSchedules(ctx context.Context, now time.Time) ([]quiver.DueSchedule, error) {
	return d.schedules(ctx, `SELECT name, next_run FROM {sched} WHERE next_run <= ?`, ns(now))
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
	res, err := d.db.ExecContext(ctx, d.q(`UPDATE {sched} SET next_run = ? WHERE name = ? AND next_run = ?`), ns(to), name, ns(from))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func filterWhere(f quiver.JobFilter) (string, []any) {
	where, args := `1 = 1`, []any{}
	for _, c := range []struct{ col, v string }{{"state", string(f.State)}, {"kind", f.Kind}, {"queue", f.Queue}} {
		if c.v != "" {
			where += ` AND ` + c.col + ` = ?`
			args = append(args, c.v)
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
		query += ` LIMIT ?`
		args = append(args, f.Limit)
	}
	rows, err := d.db.QueryContext(ctx, d.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*quiver.RawJob
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// GetJob implements quiver.AdminDriver.
func (d *Driver) GetJob(ctx context.Context, id string) (*quiver.RawJob, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	j, err := scanJob(d.db.QueryRowContext(ctx, d.q(`SELECT `+jobColumns+` FROM {jobs} WHERE id = ?`), id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, quiver.ErrJobNotFound
	}
	return j, err
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return quiver.ErrJobNotFound
	}
	return nil
}

// RetryJob implements quiver.AdminDriver.
func (d *Driver) RetryJob(ctx context.Context, id string, at time.Time) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	return affected(d.db.ExecContext(ctx, d.q(`UPDATE {jobs} SET state = 'pending', attempt = 0, error = '', scheduled_at = ?,
		completed_at = 0, seq = (SELECT MAX(seq) FROM {jobs}) + 1 WHERE id = ? AND state IN ('failed', 'cancelled')`), ns(at), id))
}

// CancelJob implements quiver.AdminDriver.
func (d *Driver) CancelJob(ctx context.Context, id string, now time.Time) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	return affected(d.db.ExecContext(ctx, d.q(`UPDATE {jobs} SET state = 'cancelled', completed_at = ?, lease = ''
		WHERE id = ? AND state IN ('pending', 'running')`), ns(now), id))
}

// DeleteJob implements quiver.AdminDriver.
func (d *Driver) DeleteJob(ctx context.Context, id string) error {
	if err := d.init(ctx); err != nil {
		return err
	}
	return affected(d.db.ExecContext(ctx, d.q(`DELETE FROM {jobs} WHERE id = ?`), id))
}

func (d *Driver) count(ctx context.Context, query string, args ...any) (int, error) {
	if err := d.init(ctx); err != nil {
		return 0, err
	}
	res, err := d.db.ExecContext(ctx, d.q(query), args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// Purge implements quiver.AdminDriver.
func (d *Driver) Purge(ctx context.Context, f quiver.JobFilter) (int, error) {
	where, args := filterWhere(f)
	return d.count(ctx, `DELETE FROM {jobs} WHERE state <> 'running' AND `+where, args...)
}

// Prune implements quiver.AdminDriver.
func (d *Driver) Prune(ctx context.Context, before time.Time) (int, error) {
	return d.count(ctx, `DELETE FROM {jobs} WHERE state IN ('completed', 'failed', 'cancelled') AND completed_at < ?`, ns(before))
}

// PauseQueue implements quiver.AdminDriver.
func (d *Driver) PauseQueue(ctx context.Context, name string) error {
	_, err := d.count(ctx, `INSERT INTO {queues} (name, paused) VALUES (?, 1) ON CONFLICT(name) DO UPDATE SET paused = 1`, name)
	return err
}

// ResumeQueue implements quiver.AdminDriver.
func (d *Driver) ResumeQueue(ctx context.Context, name string) error {
	_, err := d.count(ctx, `UPDATE {queues} SET paused = 0 WHERE name = ?`, name)
	return err
}

// QueueStats implements quiver.AdminDriver.
func (d *Driver) QueueStats(ctx context.Context) ([]quiver.QueueStats, error) {
	if err := d.init(ctx); err != nil {
		return nil, err
	}
	rows, err := d.db.QueryContext(ctx, d.q(`SELECT q.name, COALESCE(p.paused, 0), j.state, COUNT(j.id) FROM
		(SELECT queue AS name FROM {jobs} UNION SELECT name FROM {queues} WHERE paused <> 0) q
		LEFT JOIN {queues} p ON p.name = q.name
		LEFT JOIN {jobs} j ON j.queue = q.name
		GROUP BY q.name, j.state ORDER BY q.name`))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []quiver.QueueStats
	for rows.Next() {
		var name string
		var paused bool
		var state sql.NullString
		var n int
		if err := rows.Scan(&name, &paused, &state, &n); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, quiver.QueueStats{Name: name, Paused: paused, Counts: map[quiver.JobState]int{}})
		}
		if state.Valid {
			out[len(out)-1].Counts[quiver.JobState(state.String)] = n
		}
	}
	return out, rows.Err()
}
