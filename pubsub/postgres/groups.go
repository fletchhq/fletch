package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/jackc/pgx/v5"
)

// member is one consumer group subscription: a goroutine that claims the
// group's due deliveries and runs the handler on them in order.
type member struct {
	b            *Broker
	topic, group string
	fn           pubsub.Handler
	ctx          context.Context
	cancel       context.CancelFunc
	wakeCh       chan struct{}
}

func (m *member) wake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *member) stop() { m.cancel() }

// SubscribeGroup joins consumer group group on topic. The group exists
// from its first subscription by any replica and gets every message
// committed on topic after that; each message goes to one member at a
// time and is delivered at least once.
// A handler error retries the delivery after a backoff, up to the maximum
// attempts.
func (b *Broker) SubscribeGroup(ctx context.Context, topic, group string, fn pubsub.Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if group == "" {
		return nil, errors.New("postgres: empty group name")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return nil, err
	}
	// Every row that commits after this has a higher seq than any row it can
	// see, because inserts hold the publish lock until commit; so the group
	// gets every message committed after it exists, even one whose
	// transaction was already open. The group lock keeps Prune from deleting
	// such a message before the group row commits.
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, b.groupLockKey()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fmt.Sprintf(`INSERT INTO %s (group_name, topic, last_seq) VALUES ($1, $2, (SELECT COALESCE(MAX(seq), 0) FROM %s)) ON CONFLICT DO NOTHING`,
			b.groupsSQL(), b.eventsSQL()), group, topic)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("postgres: register group: %w", err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	m := &member{b: b, topic: topic, group: group, fn: fn, ctx: runCtx, cancel: cancel, wakeCh: make(chan struct{}, 1)}
	b.startMu.Lock()
	closed := b.closed
	if !closed {
		b.workers.Add(1)
	}
	b.startMu.Unlock()
	if closed {
		cancel()
		return nil, errors.New("postgres: closed")
	}
	b.mu.Lock()
	b.members[m] = struct{}{}
	b.mu.Unlock()
	go m.loop()
	return cancel, nil
}

func (m *member) loop() {
	b := m.b
	defer b.workers.Done()
	defer func() {
		b.mu.Lock()
		delete(b.members, m)
		b.mu.Unlock()
	}()
	tick := min(b.poll, time.Second)
	for {
		n, err := m.claimAndRun()
		if m.ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Default().Warn("pubsub/postgres: group claim failed", "topic", m.topic, "group", m.group, "error", err)
			n = 0
		}
		if n == claimBatch {
			continue
		}
		select {
		case <-m.ctx.Done():
			return
		case <-m.wakeCh:
		case <-time.After(tick):
		}
	}
}

type claimed struct {
	attempts int
	seq      int64
	msg      *pubsub.RawMessage
}

func (m *member) claim() ([]claimed, error) {
	b := m.b
	q := fmt.Sprintf(`WITH c AS (
	UPDATE %[1]s d SET attempts = d.attempts + 1, locked_until = now() + $4::float8 * interval '1 second'
	WHERE (d.group_name, d.topic, d.seq) IN (
		SELECT group_name, topic, seq FROM %[1]s
		WHERE group_name = $1 AND topic = $2 AND failed_at IS NULL AND available_at <= now()
			AND (locked_until IS NULL OR locked_until < now())
		ORDER BY seq LIMIT $3 FOR UPDATE SKIP LOCKED)
	RETURNING d.seq, d.attempts)
SELECT c.attempts, e.seq, e.id, e.topic, e.payload, e.meta, e.trace, e.published_at
FROM c JOIN %[2]s e ON e.seq = c.seq ORDER BY e.seq`, b.deliveriesSQL(), b.eventsSQL())
	rows, err := b.pool.Query(m.ctx, q, m.group, m.topic, claimBatch, b.visibility.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []claimed
	for rows.Next() {
		var c claimed
		var meta []byte
		c.msg = &pubsub.RawMessage{Group: m.group}
		if err := rows.Scan(&c.attempts, &c.seq, &c.msg.ID, &c.msg.Topic, &c.msg.Payload, &meta, &c.msg.Trace, &c.msg.PublishedAt); err != nil {
			return nil, err
		}
		if len(meta) > 0 {
			if err := json.Unmarshal(meta, &c.msg.Meta); err != nil {
				return nil, err
			}
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

const backfillBatch = 1000

// backfill queues a delivery for each message on the topic past the
// group's cursor and moves the cursor. The group row lock keeps two members
// from queueing a message again after one has handled and deleted it; the
// insert reads after taking it, so it sees the cursor the other one left.
func (m *member) backfill() error {
	b := m.b
	return pgx.BeginFunc(m.ctx, b.pool, func(tx pgx.Tx) error {
		var last int64
		err := tx.QueryRow(m.ctx, fmt.Sprintf(`SELECT last_seq FROM %s WHERE topic = $1 AND group_name = $2 FOR UPDATE`, b.groupsSQL()), m.topic, m.group).Scan(&last)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(m.ctx, fmt.Sprintf(`WITH ev AS (SELECT seq FROM %[1]s WHERE topic = $1 AND seq > $3 ORDER BY seq LIMIT %[4]d),
	ins AS (INSERT INTO %[2]s (group_name, topic, seq) SELECT $2, $1, seq FROM ev ON CONFLICT DO NOTHING)
UPDATE %[3]s SET last_seq = (SELECT MAX(seq) FROM ev)
WHERE topic = $1 AND group_name = $2 AND EXISTS (SELECT 1 FROM ev)`, b.eventsSQL(), b.deliveriesSQL(), b.groupsSQL(), backfillBatch), m.topic, m.group, last)
		return err
	})
}

// claimAndRun handles one batch and returns its size.
func (m *member) claimAndRun() (int, error) {
	if err := m.backfill(); err != nil {
		return 0, err
	}
	batch, err := m.claim()
	if err != nil {
		return 0, err
	}
	ctx := context.WithoutCancel(m.ctx)
	for i, c := range batch {
		if m.ctx.Err() != nil {
			m.release(ctx, batch[i:])
			return len(batch), nil
		}
		if herr := m.fn(m.ctx, c.msg); herr != nil {
			m.fail(ctx, c, herr)
			continue
		}
		if _, err := m.b.pool.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE group_name = $1 AND topic = $2 AND seq = $3`, m.b.deliveriesSQL()),
			m.group, m.topic, c.seq); err != nil {
			return len(batch), err
		}
	}
	return len(batch), nil
}

func (b *Broker) backoff(attempt int) time.Duration {
	d := b.retryDelay
	for i := 1; i < attempt && d < time.Minute; i++ {
		d *= 2
	}
	return min(d, time.Minute)
}

func (m *member) fail(ctx context.Context, c claimed, herr error) {
	b := m.b
	var err error
	if c.attempts >= b.maxAttempts {
		slog.Default().Error("pubsub/postgres: group delivery failed for good",
			"topic", m.topic, "group", m.group, "id", c.msg.ID, "attempts", c.attempts, "error", herr)
		_, err = b.pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET failed_at = now(), locked_until = NULL, last_error = $4
			WHERE group_name = $1 AND topic = $2 AND seq = $3`, b.deliveriesSQL()), m.group, m.topic, c.seq, herr.Error())
	} else {
		_, err = b.pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET available_at = now() + $5::float8 * interval '1 second', locked_until = NULL, last_error = $4
			WHERE group_name = $1 AND topic = $2 AND seq = $3`, b.deliveriesSQL()), m.group, m.topic, c.seq, herr.Error(), b.backoff(c.attempts).Seconds())
	}
	if err != nil {
		slog.Default().Warn("pubsub/postgres: recording a failed delivery", "error", err)
	}
}

// release gives back claimed deliveries the member will not run, with
// their attempts restored.
func (m *member) release(ctx context.Context, rest []claimed) {
	seqs := make([]int64, len(rest))
	for i, c := range rest {
		seqs[i] = c.seq
	}
	_, err := m.b.pool.Exec(ctx, fmt.Sprintf(`UPDATE %s SET locked_until = NULL, attempts = attempts - 1
		WHERE group_name = $1 AND topic = $2 AND seq = ANY($3)`, m.b.deliveriesSQL()), m.group, m.topic, seqs)
	if err != nil {
		slog.Default().Warn("pubsub/postgres: releasing deliveries", "error", err)
	}
}
