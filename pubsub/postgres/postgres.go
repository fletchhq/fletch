// Package postgres is a pubsub.Broker over Postgres. Messages are stored in
// a backing table and LISTEN/NOTIFY carries only a compact pointer, so
// payloads are not bound by the 8000-byte NOTIFY limit and a listener that
// was disconnected catches up from the table by sequence number.
//
// It implements every optional capability: consumer groups
// (pubsub.GroupDriver) through a deliveries table claimed with FOR UPDATE
// SKIP LOCKED, so each message is delivered at least once per group across
// replicas, normally to one member, and retried when a handler fails; patterns (pubsub.PatternDriver); and
// PublishTx (pubsub.TxDriver) inside a pgx.Tx, a *sql.Tx, or a value with
// StdTx() *sql.Tx such as a *nock.Transaction.
package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"regexp"
	"sync"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	maxNotifyPayload = 7500
	claimBatch       = 10
)

var identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,50}$`)

// Option configures a Broker.
type Option func(*Broker)

// WithTable sets the backing table name. Default "fletch_pubsub_events";
// the consumer group tables are named after it with the suffixes "_groups"
// and "_deliveries".
func WithTable(name string) Option { return func(b *Broker) { b.table = name } }

// WithChannel sets the LISTEN/NOTIFY channel. Default "fletch_pubsub".
func WithChannel(name string) Option { return func(b *Broker) { b.channel = name } }

// WithRetention sets how long stored messages are kept; 0 keeps them.
// Default 24h. Messages a consumer group has not handled are kept until it
// does.
func WithRetention(d time.Duration) Option { return func(b *Broker) { b.retention = d } }

// WithReconnectDelay sets the wait before re-establishing a lost listener
// connection. Default 1s.
func WithReconnectDelay(d time.Duration) Option { return func(b *Broker) { b.reconnect = d } }

// WithPollInterval sets how often the listener re-checks the table when no
// notification arrives. Default 30s. Consumer group members also check at
// least every second for retries that are due.
func WithPollInterval(d time.Duration) Option { return func(b *Broker) { b.poll = d } }

// WithMaxAttempts sets how many times a consumer group delivery is tried
// before it is marked failed. Default 10.
func WithMaxAttempts(n int) Option {
	return func(b *Broker) {
		if n > 0 {
			b.maxAttempts = n
		}
	}
}

// WithRetryDelay sets the wait before the first retry of a failed group
// delivery; each later retry waits twice as long, up to a minute. Default
// 1s.
func WithRetryDelay(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.retryDelay = d
		}
	}
}

// WithVisibilityTimeout sets how long a claimed group delivery stays
// hidden from other members; a handler running longer may see it
// delivered again. Default 30s.
func WithVisibilityTimeout(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.visibility = d
		}
	}
}

// Broker implements pubsub.Broker over Postgres.
type Broker struct {
	dsn         string
	pool        *pgxpool.Pool
	ownsPool    bool
	argErr      error
	table       string
	channel     string
	retention   time.Duration
	reconnect   time.Duration
	poll        time.Duration
	maxAttempts int
	retryDelay  time.Duration
	visibility  time.Duration

	startMu sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	done    chan struct{}
	connCfg *pgx.ConnConfig

	// dmu serializes table reads and dispatch so a new subscriber's start
	// position is consistent with what existing subscribers have received.
	dmu      sync.Mutex
	cursor   int64
	mu       sync.RWMutex
	topics   map[string]map[*subscriber]struct{}
	patterns map[*subscriber]string
	members  map[*member]struct{}
	workers  sync.WaitGroup
}

var (
	_ pubsub.Broker        = (*Broker)(nil)
	_ pubsub.GroupDriver   = (*Broker)(nil)
	_ pubsub.PatternDriver = (*Broker)(nil)
	_ pubsub.TxDriver      = (*Broker)(nil)
)

// New returns a Broker for a DSN string or an existing *pgxpool.Pool. It does
// no I/O; call Start (or let the first Publish/Subscribe start it).
func New(dsnOrPool any, opts ...Option) *Broker {
	b := &Broker{
		table:       "fletch_pubsub_events",
		channel:     "fletch_pubsub",
		retention:   24 * time.Hour,
		reconnect:   time.Second,
		poll:        30 * time.Second,
		maxAttempts: 10,
		retryDelay:  time.Second,
		visibility:  30 * time.Second,
		topics:      map[string]map[*subscriber]struct{}{},
		patterns:    map[*subscriber]string{},
		members:     map[*member]struct{}{},
	}
	switch v := dsnOrPool.(type) {
	case string:
		b.dsn = v
	case *pgxpool.Pool:
		b.pool = v
	default:
		b.argErr = fmt.Errorf("postgres: New wants a DSN string or *pgxpool.Pool, got %T", dsnOrPool)
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Describe reports the provider; the DSN is always redacted.
func (b *Broker) Describe() pubsub.Description {
	return pubsub.Description{
		Provider: "pubsub.postgres",
		Settings: map[string]string{
			"dsn":     pubsub.Redacted,
			"table":   b.table,
			"channel": b.channel,
		},
	}
}

func ident(name string) string { return pgx.Identifier{name}.Sanitize() }

func (b *Broker) eventsSQL() string     { return ident(b.table) }
func (b *Broker) groupsSQL() string     { return ident(b.table + "_groups") }
func (b *Broker) deliveriesSQL() string { return ident(b.table + "_deliveries") }

// SchemaSQL returns the statements that create the broker's tables with
// the default table name. Start runs them itself; migrations can run them
// ahead of time.
func SchemaSQL() string { return New("").SchemaSQL() }

// SchemaSQL returns the statements that create this broker's tables. They
// are idempotent and also upgrade a pubsub/pgnotify table.
func (b *Broker) SchemaSQL() string {
	ev, gr, dl := b.eventsSQL(), b.groupsSQL(), b.deliveriesSQL()
	return fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %[1]s (
	seq BIGSERIAL PRIMARY KEY,
	id TEXT NOT NULL,
	topic TEXT NOT NULL,
	payload BYTEA NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now());
ALTER TABLE %[1]s ADD COLUMN IF NOT EXISTS meta JSONB;
ALTER TABLE %[1]s ADD COLUMN IF NOT EXISTS trace TEXT NOT NULL DEFAULT '';
ALTER TABLE %[1]s ADD COLUMN IF NOT EXISTS published_at TIMESTAMPTZ NOT NULL DEFAULT now();
CREATE INDEX IF NOT EXISTS %[4]s ON %[1]s (created_at);
CREATE TABLE IF NOT EXISTS %[2]s (
	group_name TEXT NOT NULL,
	topic TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	PRIMARY KEY (topic, group_name));
ALTER TABLE %[2]s ADD COLUMN IF NOT EXISTS last_seq BIGINT NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS %[7]s ON %[1]s (topic, seq);
CREATE TABLE IF NOT EXISTS %[3]s (
	group_name TEXT NOT NULL,
	topic TEXT NOT NULL,
	seq BIGINT NOT NULL,
	attempts INT NOT NULL DEFAULT 0,
	available_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	locked_until TIMESTAMPTZ,
	failed_at TIMESTAMPTZ,
	last_error TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (group_name, topic, seq));
CREATE INDEX IF NOT EXISTS %[5]s ON %[3]s (group_name, topic, available_at) WHERE failed_at IS NULL;
CREATE INDEX IF NOT EXISTS %[6]s ON %[3]s (seq);`,
		ev, gr, dl, ident(b.table+"_created_idx"), ident(b.table+"_deliveries_ready_idx"), ident(b.table+"_deliveries_seq_idx"), ident(b.table+"_topic_seq_idx"))
}

func (b *Broker) lockKey() int64 {
	h := fnv.New64a()
	h.Write([]byte(b.table))
	return int64(h.Sum64())
}

// groupLockKey serializes registering a consumer group with Prune, so Prune
// cannot delete a message between a new group choosing its cursor and
// committing its row.
func (b *Broker) groupLockKey() int64 {
	h := fnv.New64a()
	h.Write([]byte(b.table + ":groups"))
	return int64(h.Sum64())
}

// Start connects, creates the tables if needed and begins listening. ctx
// bounds setup only; the listener runs until Close. Start is idempotent.
func (b *Broker) Start(ctx context.Context) error {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.closed {
		return errors.New("postgres: closed")
	}
	if b.started {
		return nil
	}
	if b.argErr != nil {
		return b.argErr
	}
	if !identRE.MatchString(b.table) || !identRE.MatchString(b.channel) {
		return fmt.Errorf("postgres: invalid table %q or channel %q", b.table, b.channel)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pool, owns := b.pool, false
	if pool == nil {
		cfg, err := pgxpool.ParseConfig(b.dsn)
		if err != nil {
			return fmt.Errorf("postgres: parse dsn: %w", errors.New("invalid connection string"))
		}
		pool, err = pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return fmt.Errorf("postgres: open pool: %w", err)
		}
		owns = true
	}
	fail := func(err error) error {
		if owns {
			pool.Close()
		}
		return err
	}
	// Two brokers starting at once would race on CREATE TABLE IF NOT EXISTS.
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, b.lockKey()); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, b.SchemaSQL())
		return err
	})
	if err != nil {
		return fail(fmt.Errorf("postgres: create tables: %w", err))
	}
	var max int64
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT COALESCE(MAX(seq), 0) FROM %s`, b.eventsSQL())).Scan(&max); err != nil {
		return fail(fmt.Errorf("postgres: read cursor: %w", err))
	}
	b.pool, b.ownsPool = pool, owns
	b.connCfg = pool.Config().ConnConfig.Copy()
	b.dmu.Lock()
	b.cursor = max
	b.dmu.Unlock()

	loopCtx, cancel := context.WithCancel(context.Background())
	b.cancel = cancel
	b.done = make(chan struct{})
	b.started = true
	go b.listen(loopCtx)
	return nil
}

// Close stops the listener and the consumer group members, ends all
// subscriptions and releases the pool if the Broker created it. It waits
// for running group handlers, so do not call it from one.
func (b *Broker) Close() error {
	b.startMu.Lock()
	if b.closed {
		b.startMu.Unlock()
		return nil
	}
	b.closed = true
	started := b.started
	b.startMu.Unlock()
	if started {
		b.cancel()
		<-b.done
	}
	b.mu.Lock()
	for _, set := range b.topics {
		for s := range set {
			s.close()
		}
	}
	for s := range b.patterns {
		s.close()
	}
	members := make([]*member, 0, len(b.members))
	for m := range b.members {
		members = append(members, m)
	}
	b.topics = map[string]map[*subscriber]struct{}{}
	b.patterns = map[*subscriber]string{}
	b.mu.Unlock()
	for _, m := range members {
		m.stop()
	}
	b.workers.Wait()
	if started && b.ownsPool {
		b.pool.Close()
	}
	return nil
}

func (b *Broker) ensureStarted(ctx context.Context) error {
	b.startMu.Lock()
	ok := b.started && !b.closed
	closed := b.closed
	b.startMu.Unlock()
	if closed {
		return errors.New("postgres: closed")
	}
	if ok {
		return nil
	}
	return b.Start(ctx)
}

// notifyPayload is the compact pointer sent with NOTIFY. The listener reads
// the table, so an oversized topic is replaced by its SHA-256 digest.
func notifyPayload(topic, id string, seq int64) string {
	type note struct {
		Topic string `json:"topic"`
		ID    string `json:"id"`
		Seq   int64  `json:"seq"`
	}
	raw, _ := json.Marshal(note{Topic: topic, ID: id, Seq: seq})
	if len(raw) >= maxNotifyPayload {
		sum := sha256.Sum256([]byte(topic))
		raw, _ = json.Marshal(note{Topic: "sha256:" + hex.EncodeToString(sum[:]), ID: id, Seq: seq})
	}
	return string(raw)
}

// executor is what publishing needs from a pool transaction or the
// caller's transaction.
type executor interface {
	exec(ctx context.Context, sql string, args ...any) error
	queryRow(ctx context.Context, sql string, args ...any) interface{ Scan(...any) error }
}

type pgxExec struct {
	db interface {
		Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
		QueryRow(context.Context, string, ...any) pgx.Row
	}
}

func (p pgxExec) exec(ctx context.Context, sql string, args ...any) error {
	_, err := p.db.Exec(ctx, sql, args...)
	return err
}

func (p pgxExec) queryRow(ctx context.Context, sql string, args ...any) interface{ Scan(...any) error } {
	return p.db.QueryRow(ctx, sql, args...)
}

type sqlExec struct{ tx *sql.Tx }

func (s sqlExec) exec(ctx context.Context, q string, args ...any) error {
	_, err := s.tx.ExecContext(ctx, q, args...)
	return err
}

func (s sqlExec) queryRow(ctx context.Context, q string, args ...any) interface{ Scan(...any) error } {
	return s.tx.QueryRowContext(ctx, q, args...)
}

func metaArg(meta map[string]string) (any, error) {
	if len(meta) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(meta)
	return string(raw), err
}

// insert stores msg and notifies listeners at commit. Consumer group
// deliveries are not queued here: a group registered while this transaction
// is open would miss it. Members queue them from the table (see backfill).
func (b *Broker) insert(ctx context.Context, ex executor, msg *pubsub.RawMessage) error {
	// Serializing inserts makes sequence order equal commit order, so a
	// "seq > cursor" read, by a listener or a consumer group, can never skip
	// a row that commits late.
	if err := ex.exec(ctx, `SELECT pg_advisory_xact_lock($1)`, b.lockKey()); err != nil {
		return err
	}
	meta, err := metaArg(msg.Meta)
	if err != nil {
		return err
	}
	payload := msg.Payload
	if payload == nil {
		payload = []byte{}
	}
	published := msg.PublishedAt
	if published.IsZero() {
		published = time.Now()
	}
	var seq int64
	err = ex.queryRow(ctx, fmt.Sprintf(`INSERT INTO %s (id, topic, payload, meta, trace, published_at) VALUES ($1, $2, $3, $4::jsonb, $5, $6) RETURNING seq`, b.eventsSQL()),
		msg.ID, msg.Topic, payload, meta, msg.Trace, published).Scan(&seq)
	if err != nil {
		return err
	}
	return ex.exec(ctx, `SELECT pg_notify($1, $2)`, b.channel, notifyPayload(msg.Topic, msg.ID, seq))
}

// Publish stores msg and notifies listeners.
func (b *Broker) Publish(ctx context.Context, msg *pubsub.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return err
	}
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error { return b.insert(ctx, pgxExec{tx}, msg) })
	if err != nil {
		return fmt.Errorf("postgres: publish: %w", err)
	}
	return nil
}

// PublishTx stores msg inside tx: a pgx.Tx, a *sql.Tx on the same
// database, or a value with StdTx() *sql.Tx such as a *nock.Transaction.
// Subscribers see it when tx commits. It holds the broker's publish lock
// until then, so keep the transaction short.
func (b *Broker) PublishTx(ctx context.Context, tx any, msg *pubsub.RawMessage) error {
	var ex executor
	if ptx, ok := tx.(pgx.Tx); ok {
		ex = pgxExec{ptx}
	} else if stx, ok := pubsub.StdTx(tx); ok {
		ex = sqlExec{stx}
	} else {
		return pubsub.ErrNoTx
	}
	if err := b.ensureStarted(ctx); err != nil {
		return err
	}
	if err := b.insert(ctx, ex, msg); err != nil {
		return fmt.Errorf("postgres: publish: %w", err)
	}
	return nil
}

// Subscribe delivers messages published on topic after it returns.
func (b *Broker) Subscribe(ctx context.Context, topic string, fn pubsub.Handler) (func(), error) {
	return b.subscribe(ctx, fn, func(s *subscriber) {
		if b.topics[topic] == nil {
			b.topics[topic] = map[*subscriber]struct{}{}
		}
		b.topics[topic][s] = struct{}{}
	}, func(s *subscriber) {
		delete(b.topics[topic], s)
		if len(b.topics[topic]) == 0 {
			delete(b.topics, topic)
		}
	})
}

// SubscribePattern delivers messages published after it returns on every
// topic pattern matches.
func (b *Broker) SubscribePattern(ctx context.Context, pattern string, fn pubsub.Handler) (func(), error) {
	if err := pubsub.ValidatePattern(pattern); err != nil {
		return nil, err
	}
	return b.subscribe(ctx, fn,
		func(s *subscriber) { b.patterns[s] = pattern },
		func(s *subscriber) { delete(b.patterns, s) })
}

func (b *Broker) subscribe(ctx context.Context, fn pubsub.Handler, add, remove func(*subscriber)) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return nil, err
	}
	s := newSubscriber(ctx, fn)

	b.dmu.Lock()
	if err := b.fetchLocked(ctx); err != nil {
		b.dmu.Unlock()
		return nil, err
	}
	b.mu.Lock()
	add(s)
	b.mu.Unlock()
	b.dmu.Unlock()
	go s.run()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			b.mu.Lock()
			remove(s)
			b.mu.Unlock()
			s.close()
		})
	}
	stop := context.AfterFunc(ctx, cleanup)
	return func() {
		stop()
		cleanup()
	}, nil
}

const eventColumns = `seq, id, topic, payload, meta, trace, published_at`

func scanEvent(row interface{ Scan(...any) error }) (int64, *pubsub.RawMessage, error) {
	var seq int64
	var meta []byte
	m := &pubsub.RawMessage{}
	if err := row.Scan(&seq, &m.ID, &m.Topic, &m.Payload, &meta, &m.Trace, &m.PublishedAt); err != nil {
		return 0, nil, err
	}
	if len(meta) > 0 {
		if err := json.Unmarshal(meta, &m.Meta); err != nil {
			return 0, nil, err
		}
	}
	return seq, m, nil
}

// catchUp reads every row after the cursor and dispatches it.
func (b *Broker) catchUp(ctx context.Context) error {
	b.dmu.Lock()
	defer b.dmu.Unlock()
	return b.fetchLocked(ctx)
}

func (b *Broker) fetchLocked(ctx context.Context) error {
	const batch = 500
	q := fmt.Sprintf(`SELECT %s FROM %s WHERE seq > $1 ORDER BY seq ASC LIMIT %d`, eventColumns, b.eventsSQL(), batch)
	for {
		rows, err := b.pool.Query(ctx, q, b.cursor)
		if err != nil {
			return fmt.Errorf("postgres: catch up: %w", err)
		}
		n := 0
		for rows.Next() {
			seq, msg, err := scanEvent(rows)
			if err != nil {
				rows.Close()
				return fmt.Errorf("postgres: catch up: %w", err)
			}
			b.cursor = seq
			n++
			b.dispatch(msg)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("postgres: catch up: %w", err)
		}
		if n < batch {
			return nil
		}
	}
}

func (b *Broker) dispatch(msg *pubsub.RawMessage) {
	b.mu.RLock()
	subs := make([]*subscriber, 0, len(b.topics[msg.Topic]))
	for s := range b.topics[msg.Topic] {
		subs = append(subs, s)
	}
	for s, p := range b.patterns {
		if pubsub.MatchPattern(p, msg.Topic) {
			subs = append(subs, s)
		}
	}
	b.mu.RUnlock()
	for _, s := range subs {
		s.push(msg.Clone())
	}
}

func (b *Broker) wakeMembers() {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for m := range b.members {
		m.wake()
	}
}

func (b *Broker) listen(ctx context.Context) {
	defer close(b.done)
	var lastClean time.Time
	for ctx.Err() == nil {
		if err := b.listenOnce(ctx, &lastClean); err != nil && ctx.Err() == nil {
			select {
			case <-ctx.Done():
			case <-time.After(b.reconnect):
			}
		}
	}
}

func (b *Broker) listenOnce(ctx context.Context, lastClean *time.Time) error {
	conn, err := pgx.ConnectConfig(ctx, b.connCfg)
	if err != nil {
		return err
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(ctx, "LISTEN "+ident(b.channel)); err != nil {
		return err
	}
	// Anything published while disconnected is in the table.
	if err := b.catchUp(ctx); err != nil {
		return err
	}
	b.wakeMembers()
	for {
		waitCtx, cancel := context.WithTimeout(ctx, b.poll)
		_, err := conn.WaitForNotification(waitCtx)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		if err := b.catchUp(ctx); err != nil {
			return err
		}
		b.wakeMembers()
		if b.retention > 0 && time.Since(*lastClean) > time.Minute {
			*lastClean = time.Now()
			if _, err := b.Prune(ctx, b.retention); err != nil && ctx.Err() == nil {
				slog.Default().Warn("pubsub/postgres: prune failed", "error", err)
			}
		}
	}
}

// Prune deletes messages stored more than olderThan ago that no consumer
// group still has to handle, and group deliveries that failed for good
// more than olderThan ago. It returns how many messages it deleted.
func (b *Broker) Prune(ctx context.Context, olderThan time.Duration) (int64, error) {
	if err := b.ensureStarted(ctx); err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-olderThan)
	var n int64
	err := pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, b.groupLockKey()); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE failed_at IS NOT NULL AND failed_at < $1`, b.deliveriesSQL()), cutoff); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s e WHERE e.created_at < $1
		AND NOT EXISTS (SELECT 1 FROM %s d WHERE d.seq = e.seq)
		AND NOT EXISTS (SELECT 1 FROM %s g WHERE g.topic = e.topic AND g.last_seq < e.seq)`,
			b.eventsSQL(), b.deliveriesSQL(), b.groupsSQL()), cutoff)
		n = tag.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("postgres: prune: %w", err)
	}
	return n, nil
}

// DeleteGroup removes consumer group group on topic and every delivery it
// had not handled. A group that is no longer used keeps collecting
// deliveries, and keeps Prune from deleting their messages, until it is
// deleted.
func (b *Broker) DeleteGroup(ctx context.Context, topic, group string) error {
	if err := b.ensureStarted(ctx); err != nil {
		return err
	}
	return pgx.BeginFunc(ctx, b.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE topic = $1 AND group_name = $2`, b.groupsSQL()), topic, group); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE topic = $1 AND group_name = $2`, b.deliveriesSQL()), topic, group)
		return err
	})
}

type subscriber struct {
	ctx    context.Context
	fn     pubsub.Handler
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []*pubsub.RawMessage
	closed bool
}

func newSubscriber(ctx context.Context, fn pubsub.Handler) *subscriber {
	s := &subscriber{ctx: ctx, fn: fn}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *subscriber) push(m *pubsub.RawMessage) {
	s.mu.Lock()
	if !s.closed {
		s.queue = append(s.queue, m)
		s.cond.Signal()
	}
	s.mu.Unlock()
}

func (s *subscriber) close() {
	s.mu.Lock()
	s.closed = true
	s.queue = nil
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *subscriber) run() {
	for {
		s.mu.Lock()
		for len(s.queue) == 0 && !s.closed {
			s.cond.Wait()
		}
		if s.closed {
			s.mu.Unlock()
			return
		}
		m := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.mu.Unlock()
		_ = s.fn(s.ctx, m)
	}
}
