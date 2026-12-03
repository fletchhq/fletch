package pubsub

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	outboxTable = "fletch_pubsub_outbox"
	outboxBatch = 100
	// DefaultOutboxMaxAttempts is how many relays may fail to publish a row
	// before it is dead-lettered.
	DefaultOutboxMaxAttempts = 10
)

// StdTx returns the *sql.Tx in tx: tx itself, or the result of its
// StdTx() method, such as a *nock.Transaction's.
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

// OutboxSchemaSQL returns the CREATE TABLE statement of the outbox table
// for dialect "sqlite" or "postgres". The Bus creates the table itself on
// first use; migrations can create it ahead of time with this.
func OutboxSchemaSQL(dialect string) string {
	if strings.EqualFold(dialect, "sqlite") {
		return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id INTEGER PRIMARY KEY AUTOINCREMENT, message TEXT NOT NULL, ` +
			`attempts INTEGER NOT NULL DEFAULT 0, last_error TEXT, dead_lettered_at TIMESTAMP)`
	}
	return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id BIGSERIAL PRIMARY KEY, message TEXT NOT NULL, ` +
		`attempts INTEGER NOT NULL DEFAULT 0, last_error TEXT, dead_lettered_at TIMESTAMPTZ)`
}

// outboxColumns are the columns added after the first outbox release, with
// their definitions per dialect, so older tables are upgraded in place.
var outboxColumns = []struct{ name, sqlite, postgres string }{
	{"attempts", "INTEGER NOT NULL DEFAULT 0", "INTEGER NOT NULL DEFAULT 0"},
	{"last_error", "TEXT", "TEXT"},
	{"dead_lettered_at", "TIMESTAMP", "TIMESTAMPTZ"},
}

// OutboxOption configures WithOutbox.
type OutboxOption func(*outbox)

// WithOutboxInterval sets how often the relay looks for committed rows.
// Default 1s.
func WithOutboxInterval(d time.Duration) OutboxOption {
	return func(o *outbox) {
		if d > 0 {
			o.interval = d
		}
	}
}

// WithOutboxMaxAttempts sets how many relays may fail to publish a row
// before it is dead-lettered: kept in the table with dead_lettered_at and
// last_error set, and skipped from then on. Default
// DefaultOutboxMaxAttempts.
func WithOutboxMaxAttempts(n int) OutboxOption {
	return func(o *outbox) {
		if n > 0 {
			o.maxAttempts = n
		}
	}
}

// outbox stores messages in the caller's transaction and relays them to
// the broker after commit.
type outbox struct {
	db          *sql.DB
	sqlite      bool
	interval    time.Duration
	maxAttempts int
	ready       atomic.Bool
	// mu keeps relays of one Bus from publishing the same rows twice on
	// SQLite, which has no row locks.
	mu sync.Mutex
}

func newOutbox(db *sql.DB, opts []OutboxOption) *outbox {
	name := strings.ToLower(fmt.Sprintf("%T", db.Driver()))
	o := &outbox{db: db, sqlite: strings.Contains(name, "sqlite"), interval: time.Second, maxAttempts: DefaultOutboxMaxAttempts}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

func (o *outbox) dialect() string {
	if o.sqlite {
		return "sqlite"
	}
	return "postgres"
}

func (o *outbox) arg(n int) string {
	if o.sqlite {
		return "?"
	}
	return fmt.Sprintf("$%d", n)
}

// outboxLockKey is the Postgres advisory lock that serializes creating the
// outbox table across processes.
const outboxLockKey = 0x666c6f62 // "flob"

// ensure creates the outbox table in the caller's transaction, so it needs
// no second connection from a pool that may have only the one tx holds.
// On SQLite the database write lock serializes the DDL. On Postgres a
// CREATE TABLE IF NOT EXISTS racing another transaction's fails with a
// unique violation on pg_type, so creators take an advisory lock that
// holds until their transaction ends; a table that already exists takes
// no lock. A table seen here may be the caller's own uncommitted DDL, so
// only the relay, which looks through db, marks the outbox ready.
func (o *outbox) ensure(ctx context.Context, tx *sql.Tx) error {
	if o.ready.Load() {
		return nil
	}
	if o.sqlite {
		_, err := tx.ExecContext(ctx, OutboxSchemaSQL("sqlite"))
		return err
	}
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, outboxTable).Scan(&exists); err != nil {
		return err
	}
	if exists {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(outboxLockKey)); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, OutboxSchemaSQL("postgres"))
	return err
}

func (o *outbox) insert(ctx context.Context, tx *sql.Tx, msg *RawMessage) error {
	if err := o.ensure(ctx, tx); err != nil {
		return fmt.Errorf("pubsub: outbox: %w", err)
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("pubsub: outbox: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+outboxTable+` (message) VALUES (`+o.arg(1)+`)`, string(raw)); err != nil {
		return fmt.Errorf("pubsub: outbox: %w", err)
	}
	return nil
}

// relay publishes committed rows in insert order and deletes the ones
// that were published. It stops at the first publish error, leaving that
// row and the rest for the next relay, so delivery is at least once. A row
// that cannot be decoded, or that has failed maxAttempts relays, is
// dead-lettered so it no longer holds up the rows behind it.
func (o *outbox) relay(ctx context.Context, publish func(context.Context, *RawMessage) error) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.ready.Load() {
		exists, err := o.exists(ctx)
		if err != nil {
			return 0, fmt.Errorf("pubsub: outbox: %w", err)
		}
		if !exists {
			return 0, nil
		}
		if err := o.upgrade(ctx); err != nil {
			return 0, fmt.Errorf("pubsub: outbox: %w", err)
		}
		o.ready.Store(true)
	}
	total := 0
	for {
		n, more, err := o.relayBatch(ctx, publish)
		total += n
		if err != nil {
			return total, fmt.Errorf("pubsub: outbox: %w", err)
		}
		if !more {
			return total, nil
		}
	}
}

// exists reports whether the outbox table has been created and committed.
// The relay never creates it, so it never waits on a writer's lock.
func (o *outbox) exists(ctx context.Context) (bool, error) {
	var n int
	q := `SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`
	if !o.sqlite {
		q = `SELECT COUNT(*) FROM pg_catalog.pg_tables WHERE tablename = $1 AND schemaname = ANY (current_schemas(false))`
	}
	err := o.db.QueryRowContext(ctx, q, outboxTable).Scan(&n)
	return n > 0, err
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

type outboxRow struct {
	id        int64
	raw       string
	attempts  int
	lastError sql.NullString
	deadAt    sql.NullTime
}

// relayBatch claims a batch of live rows by deleting it, so on SQLite the
// first statement takes the write lock and waits for it, publishes the rows
// in order, and puts back with their IDs the ones it could not publish and
// the ones it dead-lettered.
func (o *outbox) relayBatch(ctx context.Context, publish func(context.Context, *RawMessage) error) (n int, more bool, err error) {
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	lock := " FOR UPDATE SKIP LOCKED"
	if o.sqlite {
		lock = ""
	}
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`DELETE FROM %[1]s WHERE id IN (SELECT id FROM %[1]s WHERE dead_lettered_at IS NULL ORDER BY id LIMIT %[2]d%[3]s) RETURNING id, message, attempts, last_error`,
		outboxTable, outboxBatch, lock))
	if err != nil {
		return 0, false, err
	}
	var got []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.id, &r.raw, &r.attempts, &r.lastError); err != nil {
			rows.Close()
			return 0, false, err
		}
		got = append(got, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, false, err
	}
	// RETURNING order is not guaranteed; keep commit order.
	slices.SortFunc(got, func(a, b outboxRow) int { return cmp.Compare(a.id, b.id) })
	var putBack []outboxRow
	var pubErr error
	for i, r := range got {
		msg := new(RawMessage)
		if err := json.Unmarshal([]byte(r.raw), msg); err != nil {
			putBack = append(putBack, o.deadLetter(r, fmt.Errorf("decode: %w", err)))
			continue
		}
		if err := publish(ctx, msg); err != nil {
			r.attempts++
			if r.attempts >= o.maxAttempts {
				putBack = append(putBack, o.deadLetter(r, err))
				continue
			}
			r.lastError = sql.NullString{String: err.Error(), Valid: true}
			pubErr = err
			putBack = append(putBack, r)
			putBack = append(putBack, got[i+1:]...)
			break
		}
		n++
	}
	put := `INSERT INTO ` + outboxTable + ` (id, message, attempts, last_error, dead_lettered_at) VALUES (` +
		o.arg(1) + `, ` + o.arg(2) + `, ` + o.arg(3) + `, ` + o.arg(4) + `, ` + o.arg(5) + `)`
	for _, r := range putBack {
		if _, err := tx.ExecContext(ctx, put, r.id, r.raw, r.attempts, r.lastError, r.deadAt); err != nil {
			return 0, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return n, pubErr == nil && len(got) == outboxBatch, pubErr
}

func (o *outbox) deadLetter(r outboxRow, cause error) outboxRow {
	slog.Default().Error("pubsub: outbox row dead-lettered", "table", outboxTable, "id", r.id, "attempts", r.attempts, "error", cause)
	r.lastError = sql.NullString{String: cause.Error(), Valid: true}
	r.deadAt = sql.NullTime{Time: time.Now().UTC(), Valid: true}
	return r
}
