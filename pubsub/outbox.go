package pubsub

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	outboxTable = "fletch_pubsub_outbox"
	outboxBatch = 100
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
		return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id INTEGER PRIMARY KEY AUTOINCREMENT, message TEXT NOT NULL)`
	}
	return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id BIGSERIAL PRIMARY KEY, message TEXT NOT NULL)`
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

// outbox stores messages in the caller's transaction and relays them to
// the broker after commit.
type outbox struct {
	db       *sql.DB
	sqlite   bool
	interval time.Duration
	ready    atomic.Bool
	// mu keeps relays of one Bus from publishing the same rows twice on
	// SQLite, which has no row locks.
	mu sync.Mutex
}

func newOutbox(db *sql.DB, opts []OutboxOption) *outbox {
	name := strings.ToLower(fmt.Sprintf("%T", db.Driver()))
	o := &outbox{db: db, sqlite: strings.Contains(name, "sqlite"), interval: time.Second}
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
// row and the rest for the next relay, so delivery is at least once.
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

// relayBatch claims a batch by deleting it, so on SQLite the first
// statement takes the write lock and waits for it, publishes the rows in
// order, and puts back the ones it could not publish with their IDs.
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
	rows, err := tx.QueryContext(ctx, fmt.Sprintf(`DELETE FROM %[1]s WHERE id IN (SELECT id FROM %[1]s ORDER BY id LIMIT %[2]d%[3]s) RETURNING id, message`,
		outboxTable, outboxBatch, lock))
	if err != nil {
		return 0, false, err
	}
	type row struct {
		id  int64
		raw string
	}
	var got []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.raw); err != nil {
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
	slices.SortFunc(got, func(a, b row) int { return cmp.Compare(a.id, b.id) })
	var pubErr error
	for _, r := range got {
		msg := new(RawMessage)
		if err := json.Unmarshal([]byte(r.raw), msg); err != nil {
			return 0, false, err
		}
		if pubErr = publish(ctx, msg); pubErr != nil {
			break
		}
		n++
	}
	if pubErr != nil {
		put := `INSERT INTO ` + outboxTable + ` (id, message) VALUES (` + o.arg(1) + `, ` + o.arg(2) + `)`
		for _, r := range got[n:] {
			if _, err := tx.ExecContext(ctx, put, r.id, r.raw); err != nil {
				return 0, false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return n, pubErr == nil && len(got) == outboxBatch, pubErr
}
