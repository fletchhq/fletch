// Package goqite is a SQLite-backed quiver.Queue over an app-supplied
// *sql.DB. It follows goqite's design, a single table with a visibility
// timeout, but keeps every time decision in Go so queues run on a virtual
// clock in tests. It needs a pure-Go SQLite driver such as modernc.org/sqlite
// registered by the app; this package imports no driver.
package goqite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

var identRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Table names. Change them with WithTables.
const (
	DefaultJobsTable      = "quiver_jobs"
	DefaultSchedulesTable = "quiver_schedules"
)

type tables struct{ jobs, schedules string }

type backend struct {
	db     *sql.DB
	t      tables
	initEr error

	mu    sync.Mutex
	ready bool
}

// New returns a queue stored in db. Tables are created on first use, not here.
func New(db *sql.DB, opts ...quiver.Option) quiver.Queue {
	return NewWithTables(db, DefaultJobsTable, DefaultSchedulesTable, opts...)
}

// NewWithTables is New with custom job and schedule table names.
func NewWithTables(db *sql.DB, jobs, schedules string, opts ...quiver.Option) quiver.Queue {
	t := tables{jobs: jobs, schedules: schedules}
	b := &backend{db: db, t: t}
	switch {
	case db == nil:
		b.initEr = errors.New("quiver/goqite: nil *sql.DB")
	case !identRe.MatchString(t.jobs) || !identRe.MatchString(t.schedules):
		b.initEr = fmt.Errorf("quiver/goqite: invalid table names %q, %q", t.jobs, t.schedules)
	}
	return quiver.NewQueue(b, quiver.NewConfig(opts...), quiver.Description{
		Provider: "quiver.goqite",
		Settings: map[string]string{"jobs_table": t.jobs, "schedules_table": t.schedules},
	})
}

func (b *backend) q(s string) string {
	return strings.NewReplacer("{jobs}", b.t.jobs, "{sched}", b.t.schedules).Replace(s)
}

func (b *backend) init(ctx context.Context) error {
	if b.initEr != nil {
		return b.initEr
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ready {
		return nil
	}
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS {jobs} (
			id TEXT PRIMARY KEY,
			seq INTEGER NOT NULL,
			kind TEXT NOT NULL,
			payload BLOB NOT NULL,
			attempt INTEGER NOT NULL DEFAULT 0,
			max_attempts INTEGER NOT NULL,
			visible_at INTEGER NOT NULL,
			dead INTEGER NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS {jobs}_visible ON {jobs} (dead, visible_at, seq)`,
		`CREATE TABLE IF NOT EXISTS {sched} (
			name TEXT PRIMARY KEY,
			spec TEXT NOT NULL,
			next_run INTEGER NOT NULL
		)`,
	} {
		if _, err := b.db.ExecContext(ctx, b.q(stmt)); err != nil {
			return err
		}
	}
	b.ready = true
	return nil
}

func ns(t time.Time) int64 { return t.UnixNano() }

func (b *backend) Enqueue(ctx context.Context, j quiver.Job, runAt time.Time) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	payload := j.Payload
	if payload == nil {
		payload = []byte{}
	}
	_, err := b.db.ExecContext(ctx, b.q(`INSERT INTO {jobs} (id, seq, kind, payload, max_attempts, visible_at)
		VALUES (?, COALESCE((SELECT MAX(seq) FROM {jobs}), 0) + 1, ?, ?, ?, ?)`),
		j.ID, j.Kind, payload, j.MaxAttempts, ns(runAt))
	return err
}

func (b *backend) Claim(ctx context.Context, kinds []string, now time.Time, lease time.Duration) (quiver.Job, bool, error) {
	if err := b.init(ctx); err != nil {
		return quiver.Job{}, false, err
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(kinds)), ",")
	args := []any{ns(now.Add(lease))}
	args = append(args, ns(now))
	for _, k := range kinds {
		args = append(args, k)
	}
	var j quiver.Job
	err := b.db.QueryRowContext(ctx, b.q(`UPDATE {jobs} SET attempt = attempt + 1, visible_at = ?
		WHERE id = (SELECT id FROM {jobs} WHERE dead = 0 AND visible_at <= ? AND kind IN (`+marks+`)
			ORDER BY visible_at, seq LIMIT 1)
		RETURNING id, kind, payload, attempt, max_attempts`), args...).
		Scan(&j.ID, &j.Kind, &j.Payload, &j.Attempt, &j.MaxAttempts)
	if errors.Is(err, sql.ErrNoRows) {
		return quiver.Job{}, false, nil
	}
	if err != nil {
		return quiver.Job{}, false, err
	}
	return j, true, nil
}

func (b *backend) Ack(ctx context.Context, j quiver.Job) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	_, err := b.db.ExecContext(ctx, b.q(`DELETE FROM {jobs} WHERE id = ? AND attempt = ?`), j.ID, j.Attempt)
	return err
}

func (b *backend) Retry(ctx context.Context, j quiver.Job, at time.Time) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	_, err := b.db.ExecContext(ctx, b.q(`UPDATE {jobs} SET visible_at = ? WHERE id = ? AND attempt = ?`), ns(at), j.ID, j.Attempt)
	return err
}

func (b *backend) Bury(ctx context.Context, j quiver.Job, reason string) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	_, err := b.db.ExecContext(ctx, b.q(`UPDATE {jobs} SET dead = 1, error = ? WHERE id = ? AND attempt = ?`), reason, j.ID, j.Attempt)
	return err
}

func (b *backend) RegisterSchedule(ctx context.Context, name, spec string, next time.Time) error {
	if err := b.init(ctx); err != nil {
		return err
	}
	_, err := b.db.ExecContext(ctx, b.q(`INSERT INTO {sched} (name, spec, next_run) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET spec = excluded.spec, next_run = excluded.next_run
		WHERE {sched}.spec <> excluded.spec`), name, spec, ns(next))
	return err
}

func (b *backend) DueSchedules(ctx context.Context, now time.Time) ([]quiver.DueSchedule, error) {
	if err := b.init(ctx); err != nil {
		return nil, err
	}
	rows, err := b.db.QueryContext(ctx, b.q(`SELECT name, next_run FROM {sched} WHERE next_run <= ?`), ns(now))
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
	res, err := b.db.ExecContext(ctx, b.q(`UPDATE {sched} SET next_run = ? WHERE name = ? AND next_run = ?`), ns(to), name, ns(from))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
