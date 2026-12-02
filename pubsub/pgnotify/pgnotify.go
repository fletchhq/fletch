// Package pgnotify is a pubsub.Broker over Postgres LISTEN/NOTIFY. Messages
// are stored in a backing table and NOTIFY carries only a compact pointer, so
// payloads are not bound by the 8000-byte NOTIFY limit and a listener that was
// disconnected catches up from the table by sequence number.
package pgnotify

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"regexp"
	"sync"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const maxNotifyPayload = 7500

var identRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,62}$`)

// Option configures a Broker.
type Option func(*Broker)

// WithTable sets the backing table name. Default "fletch_pubsub_events".
func WithTable(name string) Option { return func(b *Broker) { b.table = name } }

// WithChannel sets the LISTEN/NOTIFY channel. Default "fletch_pubsub".
func WithChannel(name string) Option { return func(b *Broker) { b.channel = name } }

// WithRetention sets how long stored messages are kept. Default 24h.
func WithRetention(d time.Duration) Option { return func(b *Broker) { b.retention = d } }

// WithReconnectDelay sets the wait before re-establishing a lost listener
// connection. Default 1s.
func WithReconnectDelay(d time.Duration) Option { return func(b *Broker) { b.reconnect = d } }

// WithPollInterval sets how often the listener re-checks the table when no
// notification arrives. Default 30s.
func WithPollInterval(d time.Duration) Option { return func(b *Broker) { b.poll = d } }

// Broker implements pubsub.Broker over Postgres.
type Broker struct {
	dsn       string
	pool      *pgxpool.Pool
	ownsPool  bool
	argErr    error
	table     string
	channel   string
	retention time.Duration
	reconnect time.Duration
	poll      time.Duration

	startMu sync.Mutex
	started bool
	closed  bool
	cancel  context.CancelFunc
	done    chan struct{}
	connCfg *pgx.ConnConfig

	// dmu serializes table reads and dispatch so a new subscriber's start
	// position is consistent with what existing subscribers have received.
	dmu    sync.Mutex
	cursor int64
	mu     sync.RWMutex
	topics map[string]map[*subscriber]struct{}
}

var _ pubsub.Broker = (*Broker)(nil)

// New returns a Broker for a DSN string or an existing *pgxpool.Pool. It does
// no I/O; call Start (or let the first Publish/Subscribe start it).
func New(dsnOrPool any, opts ...Option) *Broker {
	b := &Broker{
		table:     "fletch_pubsub_events",
		channel:   "fletch_pubsub",
		retention: 24 * time.Hour,
		reconnect: time.Second,
		poll:      30 * time.Second,
		topics:    map[string]map[*subscriber]struct{}{},
	}
	switch v := dsnOrPool.(type) {
	case string:
		b.dsn = v
	case *pgxpool.Pool:
		b.pool = v
	default:
		b.argErr = fmt.Errorf("pgnotify: New wants a DSN string or *pgxpool.Pool, got %T", dsnOrPool)
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Describe reports the provider; the DSN is always redacted.
func (b *Broker) Describe() pubsub.Description {
	return pubsub.Description{
		Provider: "pubsub.pgnotify",
		Settings: map[string]string{
			"dsn":     pubsub.Redacted,
			"table":   b.table,
			"channel": b.channel,
		},
	}
}

func (b *Broker) tableSQL() string { return pgx.Identifier{b.table}.Sanitize() }

func (b *Broker) lockKey() int64 {
	h := fnv.New64a()
	h.Write([]byte(b.table))
	return int64(h.Sum64())
}

// Start connects, creates the backing table if needed and begins listening.
// ctx bounds setup only; the listener runs until Close. Start is idempotent.
func (b *Broker) Start(ctx context.Context) error {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.closed {
		return errors.New("pgnotify: closed")
	}
	if b.started {
		return nil
	}
	if b.argErr != nil {
		return b.argErr
	}
	if !identRE.MatchString(b.table) || !identRE.MatchString(b.channel) {
		return fmt.Errorf("pgnotify: invalid table %q or channel %q", b.table, b.channel)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pool, owns := b.pool, false
	if pool == nil {
		cfg, err := pgxpool.ParseConfig(b.dsn)
		if err != nil {
			return fmt.Errorf("pgnotify: parse dsn: %w", errors.New("invalid connection string"))
		}
		pool, err = pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			return fmt.Errorf("pgnotify: open pool: %w", err)
		}
		owns = true
	}
	fail := func(err error) error {
		if owns {
			pool.Close()
		}
		return err
	}
	_, err := pool.Exec(ctx, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
		seq BIGSERIAL PRIMARY KEY,
		id TEXT NOT NULL,
		topic TEXT NOT NULL,
		payload BYTEA NOT NULL,
		created_at TIMESTAMPTZ NOT NULL DEFAULT now())`, b.tableSQL()))
	if err != nil {
		return fail(fmt.Errorf("pgnotify: create table: %w", err))
	}
	var max int64
	if err := pool.QueryRow(ctx, fmt.Sprintf(`SELECT COALESCE(MAX(seq), 0) FROM %s`, b.tableSQL())).Scan(&max); err != nil {
		return fail(fmt.Errorf("pgnotify: read cursor: %w", err))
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

// Close stops the listener, ends all subscriptions and releases the pool if
// the Broker created it.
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
	b.topics = map[string]map[*subscriber]struct{}{}
	b.mu.Unlock()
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
		return errors.New("pgnotify: closed")
	}
	if ok {
		return nil
	}
	return b.Start(ctx)
}

func newID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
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

// Publish stores payload and notifies listeners.
func (b *Broker) Publish(ctx context.Context, topic string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return err
	}
	tx, err := b.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pgnotify: publish: %w", err)
	}
	defer tx.Rollback(context.Background())
	// Serializing inserts makes sequence order equal commit order, so a
	// listener's "seq > cursor" read can never skip a row that commits late.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, b.lockKey()); err != nil {
		return fmt.Errorf("pgnotify: publish: %w", err)
	}
	id := newID()
	if payload == nil {
		payload = []byte{}
	}
	var seq int64
	err = tx.QueryRow(ctx, fmt.Sprintf(`INSERT INTO %s (id, topic, payload) VALUES ($1, $2, $3) RETURNING seq`, b.tableSQL()),
		id, topic, payload).Scan(&seq)
	if err != nil {
		return fmt.Errorf("pgnotify: publish: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT pg_notify($1, $2)`, b.channel, notifyPayload(topic, id, seq)); err != nil {
		return fmt.Errorf("pgnotify: publish: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("pgnotify: publish: %w", err)
	}
	return nil
}

// Subscribe delivers messages published after it returns.
func (b *Broker) Subscribe(ctx context.Context, topic string, fn func([]byte)) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil subscriber")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return nil, err
	}
	s := newSubscriber(fn)

	b.dmu.Lock()
	if err := b.fetchLocked(ctx); err != nil {
		b.dmu.Unlock()
		return nil, err
	}
	b.mu.Lock()
	if b.topics[topic] == nil {
		b.topics[topic] = map[*subscriber]struct{}{}
	}
	b.topics[topic][s] = struct{}{}
	b.mu.Unlock()
	b.dmu.Unlock()
	go s.run()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.topics[topic], s)
			if len(b.topics[topic]) == 0 {
				delete(b.topics, topic)
			}
			b.mu.Unlock()
			s.close()
		})
	}
	stop := context.AfterFunc(ctx, cleanup)
	cancel := func() {
		stop()
		cleanup()
	}
	return cancel, nil
}

// catchUp reads every row after the cursor and dispatches it.
func (b *Broker) catchUp(ctx context.Context) error {
	b.dmu.Lock()
	defer b.dmu.Unlock()
	return b.fetchLocked(ctx)
}

func (b *Broker) fetchLocked(ctx context.Context) error {
	const batch = 500
	q := fmt.Sprintf(`SELECT seq, topic, payload FROM %s WHERE seq > $1 ORDER BY seq ASC LIMIT %d`, b.tableSQL(), batch)
	for {
		rows, err := b.pool.Query(ctx, q, b.cursor)
		if err != nil {
			return fmt.Errorf("pgnotify: catch up: %w", err)
		}
		n := 0
		for rows.Next() {
			var seq int64
			var topic string
			var payload []byte
			if err := rows.Scan(&seq, &topic, &payload); err != nil {
				rows.Close()
				return fmt.Errorf("pgnotify: catch up: %w", err)
			}
			b.cursor = seq
			n++
			b.dispatch(topic, payload)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("pgnotify: catch up: %w", err)
		}
		if n < batch {
			return nil
		}
	}
}

func (b *Broker) dispatch(topic string, payload []byte) {
	b.mu.RLock()
	subs := make([]*subscriber, 0, len(b.topics[topic]))
	for s := range b.topics[topic] {
		subs = append(subs, s)
	}
	b.mu.RUnlock()
	for _, s := range subs {
		s.push(append([]byte(nil), payload...))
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
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{b.channel}.Sanitize()); err != nil {
		return err
	}
	// Anything published while disconnected is in the table.
	if err := b.catchUp(ctx); err != nil {
		return err
	}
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
		if b.retention > 0 && time.Since(*lastClean) > time.Minute {
			*lastClean = time.Now()
			_, _ = b.pool.Exec(ctx, fmt.Sprintf(`DELETE FROM %s WHERE created_at < now() - $1::interval`, b.tableSQL()),
				fmt.Sprintf("%d seconds", int64(b.retention.Seconds())))
		}
	}
}

type subscriber struct {
	fn     func([]byte)
	mu     sync.Mutex
	cond   *sync.Cond
	queue  [][]byte
	closed bool
}

func newSubscriber(fn func([]byte)) *subscriber {
	s := &subscriber{fn: fn}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *subscriber) push(p []byte) {
	s.mu.Lock()
	if !s.closed {
		s.queue = append(s.queue, p)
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
		p := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.mu.Unlock()
		s.fn(p)
	}
}
