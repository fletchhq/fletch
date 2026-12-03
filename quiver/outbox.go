package quiver

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	outboxTable = "quiver_outbox"
	outboxBatch = 100
	// outboxMaxAttempts is how many relays may fail to store a row before
	// it is dead-lettered.
	outboxMaxAttempts = 10
)

// outboxColumns are the columns added after the first outbox release, with
// their definitions per dialect, so older tables are upgraded in place.
var outboxColumns = []struct{ name, sqlite, postgres string }{
	{"attempts", "INTEGER NOT NULL DEFAULT 0", "INTEGER NOT NULL DEFAULT 0"},
	{"last_error", "TEXT", "TEXT"},
	{"dead_lettered_at", "TIMESTAMP", "TIMESTAMPTZ"},
}

// outbox stores jobs in the caller's transaction and relays them to the
// driver after commit.
type outbox struct {
	db     *sql.DB
	sqlite bool
	ready  atomic.Bool
}

func newOutbox(db *sql.DB) *outbox {
	name := strings.ToLower(fmt.Sprintf("%T", db.Driver()))
	return &outbox{db: db, sqlite: strings.Contains(name, "sqlite")}
}

func (o *outbox) ddl() string {
	if o.sqlite {
		return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id INTEGER PRIMARY KEY AUTOINCREMENT, job TEXT NOT NULL, ` +
			`attempts INTEGER NOT NULL DEFAULT 0, last_error TEXT, dead_lettered_at TIMESTAMP)`
	}
	return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id BIGSERIAL PRIMARY KEY, job TEXT NOT NULL, ` +
		`attempts INTEGER NOT NULL DEFAULT 0, last_error TEXT, dead_lettered_at TIMESTAMPTZ)`
}

// upgrade adds the columns a table made by an older release lacks.
func (o *outbox) upgrade(ctx context.Context) error {
	q := `SELECT name FROM pragma_table_info('` + outboxTable + `')`
	if !o.sqlite {
		q = `SELECT column_name FROM information_schema.columns WHERE table_name = '` + outboxTable + `' AND table_schema = ANY (current_schemas(false))`
	}
	rows, err := o.db.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		have[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range outboxColumns {
		if have[c.name] {
			continue
		}
		stmt := `ALTER TABLE ` + outboxTable + ` ADD COLUMN ` + c.name + ` ` + c.sqlite
		if !o.sqlite {
			stmt = `ALTER TABLE ` + outboxTable + ` ADD COLUMN IF NOT EXISTS ` + c.name + ` ` + c.postgres
		}
		if _, err := o.db.ExecContext(ctx, stmt); err != nil && !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (o *outbox) ensure(ctx context.Context, ex execer) error {
	if o.ready.Load() {
		return nil
	}
	_, err := ex.ExecContext(ctx, o.ddl())
	return err
}

func (o *outbox) insert(ctx context.Context, tx *sql.Tx, jobs []*RawJob) error {
	if err := o.ensure(ctx, tx); err != nil {
		return fmt.Errorf("quiver: outbox: %w", err)
	}
	q := `INSERT INTO ` + outboxTable + ` (job) VALUES ($1)`
	if o.sqlite {
		q = `INSERT INTO ` + outboxTable + ` (job) VALUES (?)`
	}
	for _, j := range jobs {
		b, err := json.Marshal(j)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, q, string(b)); err != nil {
			return fmt.Errorf("quiver: outbox: %w", err)
		}
	}
	return nil
}

// relay moves committed outbox rows to the driver with store, a batch at a
// time, deleting them in the same transaction. When a batch fails, its jobs
// are stored one at a time in order up to the first failure, which is left
// with the rest for the next relay. A row that cannot be decoded, or that
// has failed outboxMaxAttempts relays, is dead-lettered so it no longer
// holds up the rows behind it.
func (o *outbox) relay(ctx context.Context, store func(context.Context, []*RawJob) error) error {
	if !o.ready.Load() {
		if err := o.ensure(ctx, o.db); err != nil {
			return fmt.Errorf("quiver: outbox: %w", err)
		}
		if err := o.upgrade(ctx); err != nil {
			return fmt.Errorf("quiver: outbox: %w", err)
		}
		o.ready.Store(true)
	}
	lock := " FOR UPDATE SKIP LOCKED"
	if o.sqlite {
		lock = ""
	}
	q := fmt.Sprintf(`DELETE FROM %[1]s WHERE id IN (SELECT id FROM %[1]s WHERE dead_lettered_at IS NULL ORDER BY id LIMIT %[2]d%[3]s) RETURNING id, job, attempts, last_error`, outboxTable, outboxBatch, lock)
	for {
		more, err := o.relayBatch(ctx, q, store)
		if err != nil {
			return fmt.Errorf("quiver: outbox: %w", err)
		}
		if !more {
			return nil
		}
	}
}

type outboxRow struct {
	id        int64
	raw       string
	job       *RawJob
	attempts  int
	lastError sql.NullString
	deadAt    sql.NullTime
}

func (o *outbox) relayBatch(ctx context.Context, q string, store func(context.Context, []*RawJob) error) (bool, error) {
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, q)
	if err != nil {
		return false, err
	}
	var got []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.id, &r.raw, &r.attempts, &r.lastError); err != nil {
			rows.Close()
			return false, err
		}
		got = append(got, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(got) == 0 {
		return false, nil
	}
	// RETURNING order is not guaranteed; keep commit order.
	slices.SortFunc(got, func(a, b outboxRow) int { return cmp.Compare(a.id, b.id) })
	var putBack, live []outboxRow
	for _, r := range got {
		r.job = new(RawJob)
		if err := json.Unmarshal([]byte(r.raw), r.job); err != nil {
			putBack = append(putBack, deadLetter(r, fmt.Errorf("decode: %w", err)))
			continue
		}
		live = append(live, r)
	}
	jobs := make([]*RawJob, len(live))
	for i, r := range live {
		jobs[i] = r.job
	}
	var storeErr error
	if len(jobs) > 0 {
		storeErr = store(ctx, jobs)
	}
	if storeErr != nil {
		storeErr = nil
		for i, r := range live {
			err := store(ctx, []*RawJob{r.job})
			if err == nil {
				continue
			}
			r.attempts++
			if r.attempts >= outboxMaxAttempts {
				putBack = append(putBack, deadLetter(r, err))
				continue
			}
			r.lastError = sql.NullString{String: err.Error(), Valid: true}
			storeErr = err
			putBack = append(putBack, r)
			putBack = append(putBack, live[i+1:]...)
			break
		}
	}
	put := `INSERT INTO ` + outboxTable + ` (id, job, attempts, last_error, dead_lettered_at) VALUES ($1, $2, $3, $4, $5)`
	if o.sqlite {
		put = `INSERT INTO ` + outboxTable + ` (id, job, attempts, last_error, dead_lettered_at) VALUES (?, ?, ?, ?, ?)`
	}
	for _, r := range putBack {
		if _, err := tx.ExecContext(ctx, put, r.id, r.raw, r.attempts, r.lastError, r.deadAt); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return storeErr == nil && len(got) == outboxBatch, storeErr
}

func deadLetter(r outboxRow, cause error) outboxRow {
	slog.Default().Error("quiver: outbox row dead-lettered", "table", outboxTable, "id", r.id, "attempts", r.attempts, "error", cause)
	r.lastError = sql.NullString{String: cause.Error(), Valid: true}
	r.deadAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	return r
}
