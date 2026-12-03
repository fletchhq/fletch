package quiver

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
)

const (
	outboxTable = "quiver_outbox"
	outboxBatch = 100
)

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
		return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id INTEGER PRIMARY KEY AUTOINCREMENT, job TEXT NOT NULL)`
	}
	return `CREATE TABLE IF NOT EXISTS ` + outboxTable + ` (id BIGSERIAL PRIMARY KEY, job TEXT NOT NULL)`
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
// time, deleting them in the same transaction. A failed store rolls the
// rows back for the next relay.
func (o *outbox) relay(ctx context.Context, store func(context.Context, []*RawJob) error) error {
	if err := o.ensure(ctx, o.db); err != nil {
		return fmt.Errorf("quiver: outbox: %w", err)
	}
	o.ready.Store(true)
	lock := " FOR UPDATE SKIP LOCKED"
	if o.sqlite {
		lock = ""
	}
	q := fmt.Sprintf(`DELETE FROM %[1]s WHERE id IN (SELECT id FROM %[1]s ORDER BY id LIMIT %[2]d%[3]s) RETURNING id, job`, outboxTable, outboxBatch, lock)
	for {
		n, err := o.relayBatch(ctx, q, store)
		if err != nil {
			return fmt.Errorf("quiver: outbox: %w", err)
		}
		if n < outboxBatch {
			return nil
		}
	}
}

func (o *outbox) relayBatch(ctx context.Context, q string, store func(context.Context, []*RawJob) error) (int, error) {
	tx, err := o.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, q)
	if err != nil {
		return 0, err
	}
	type row struct {
		id  int64
		job *RawJob
	}
	var got []row
	for rows.Next() {
		var r row
		var raw string
		if err := rows.Scan(&r.id, &raw); err != nil {
			rows.Close()
			return 0, err
		}
		r.job = new(RawJob)
		if err := json.Unmarshal([]byte(raw), r.job); err != nil {
			rows.Close()
			return 0, err
		}
		got = append(got, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(got) == 0 {
		return 0, nil
	}
	// RETURNING order is not guaranteed; keep commit order.
	slices.SortFunc(got, func(a, b row) int { return cmp.Compare(a.id, b.id) })
	jobs := make([]*RawJob, len(got))
	for i, r := range got {
		jobs[i] = r.job
	}
	if err := store(ctx, jobs); err != nil {
		return 0, err
	}
	return len(got), tx.Commit()
}
