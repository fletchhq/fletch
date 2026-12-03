package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/pubsub/pubsubtest"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestConstructorDoesNoIO(t *testing.T) {
	b := New("postgres://u:p@203.0.113.1:1/db?sslmode=disable")
	if b.pool != nil {
		t.Fatal("constructor opened a pool")
	}
	start := time.Now()
	New("postgres://u:p@203.0.113.1:1/db")
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("constructor blocked")
	}
}

func TestBadArgumentSurfacesOnStart(t *testing.T) {
	if err := New(42).Start(context.Background()); err == nil {
		t.Fatal("expected error")
	}
	if err := New("x", WithTable("bad name;")).Start(context.Background()); err == nil {
		t.Fatal("expected invalid table error")
	}
}

func TestDescribeRedactsDSN(t *testing.T) {
	d := New("postgres://user:hunter2@db.internal/app").Describe()
	if d.Provider != "pubsub.postgres" {
		t.Fatal(d.Provider)
	}
	if d.Settings["dsn"] != pubsub.Redacted {
		t.Fatalf("dsn not redacted: %v", d.Settings)
	}
	for _, v := range d.Settings {
		if strings.Contains(v, "hunter2") {
			t.Fatal("secret leaked")
		}
	}
	if caps := pubsub.Capabilities(New("x")); strings.Join(caps, ",") != "groups,patterns,tx" {
		t.Fatalf("capabilities %v", caps)
	}
}

func TestNotifyPayloadIsCompact(t *testing.T) {
	for _, topic := range []string{"orders", "", strings.Repeat("t", 20000)} {
		p := notifyPayload(topic, "abc", 1<<40)
		if len(p) >= 8000 {
			t.Fatalf("payload %d bytes", len(p))
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(p), &got); err != nil {
			t.Fatalf("%q %v", p, err)
		}
		for _, k := range []string{"topic", "id", "seq"} {
			if _, ok := got[k]; !ok {
				t.Fatalf("topic len %d: missing %q in %q", len(topic), k, p)
			}
		}
	}
}

func TestSchemaSQLNamesTablesAfterTheEventsTable(t *testing.T) {
	s := New("", WithTable("evts")).SchemaSQL()
	for _, want := range []string{`CREATE TABLE IF NOT EXISTS "evts" (`, `"evts_groups"`, `"evts_deliveries"`, `ADD COLUMN IF NOT EXISTS published_at`} {
		if !strings.Contains(s, want) {
			t.Fatalf("schema lacks %q:\n%s", want, s)
		}
	}
	if !strings.Contains(SchemaSQL(), `"fletch_pubsub_events_deliveries"`) {
		t.Fatal("default schema")
	}
}

func TestBackoffDoublesUpToAMinute(t *testing.T) {
	b := New("", WithRetryDelay(time.Second))
	for attempt, want := range map[int]time.Duration{1: time.Second, 2: 2 * time.Second, 3: 4 * time.Second, 7: time.Minute, 30: time.Minute} {
		if got := b.backoff(attempt); got != want {
			t.Errorf("backoff(%d) = %v, want %v", attempt, got, want)
		}
	}
}

func dsn(t *testing.T) string {
	t.Helper()
	for _, k := range []string{"FLETCH_TEST_POSTGRES_DSN", "POSTGRES_DSN"} {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	if ci := os.Getenv("CI"); strings.EqualFold(ci, "true") || ci == "1" {
		t.Fatal("POSTGRES_DSN not set in CI")
	}
	t.Skip("set FLETCH_TEST_POSTGRES_DSN to run against a real Postgres")
	return ""
}

func dropTables(b *Broker) {
	ctx := context.Background()
	for _, tbl := range []string{b.deliveriesSQL(), b.groupsSQL(), b.eventsSQL()} {
		_, _ = b.pool.Exec(ctx, "DROP TABLE IF EXISTS "+tbl)
	}
}

func newBroker(t *testing.T, opts ...Option) *Broker {
	t.Helper()
	name := "t_" + pubsub.NewID()[:12]
	return newNamed(t, name, opts...)
}

func newNamed(t *testing.T, name string, opts ...Option) *Broker {
	t.Helper()
	b := New(dsn(t), append([]Option{WithTable(name), WithChannel(name), WithReconnectDelay(300 * time.Millisecond), WithRetryDelay(50 * time.Millisecond)}, opts...)...)
	if err := b.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		b.Close()
		p := New(dsn(t), WithTable(name), WithChannel(name))
		if p.Start(context.Background()) == nil {
			dropTables(p)
			p.Close()
		}
	})
	return b
}

func TestConformance(t *testing.T) {
	d := dsn(t)
	db := stdlib.OpenDB(*mustConnConfig(t, d))
	t.Cleanup(func() { db.Close() })
	pubsubtest.RunDriverSuite(t, func(t *testing.T) pubsub.Broker { return newBroker(t) },
		pubsubtest.WithTx(func(t *testing.T, _ pubsub.Broker) (any, func() error, func() error) {
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			return tx, tx.Commit, tx.Rollback
		}))
}

func mustConnConfig(t *testing.T, d string) *pgx.ConnConfig {
	cfg, err := pgx.ParseConfig(d)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// nockLike has the StdTx method of *nock.Transaction.
type nockLike struct{ tx *sql.Tx }

func (n nockLike) StdTx() *sql.Tx { return n.tx }

func TestPublishTxAcceptsEveryTxType(t *testing.T) {
	b := newBroker(t)
	ctx := context.Background()
	ch := make(chan string, 8)
	cancel, err := b.Subscribe(ctx, "tx", func(_ context.Context, m *pubsub.RawMessage) error { ch <- string(m.Payload); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	db := stdlib.OpenDBFromPool(b.pool)
	defer db.Close()

	ptx, err := b.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := pubsub.PublishRawTx(ctx, b, ptx, "tx", []byte("pgx")); err != nil {
		t.Fatal(err)
	}
	if err := ptx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	stx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := pubsub.PublishRawTx(ctx, b, stx, "tx", []byte("sql")); err != nil {
		t.Fatal(err)
	}
	if err := stx.Commit(); err != nil {
		t.Fatal(err)
	}
	ntx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := pubsub.PublishRawTx(ctx, b, nockLike{ntx}, "tx", []byte("nock")); err != nil {
		t.Fatal(err)
	}
	if err := ntx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"pgx", "sql", "nock"} {
		select {
		case got := <-ch:
			if got != want {
				t.Fatalf("got %q want %q", got, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("missed %q", want)
		}
	}
	if err := b.PublishTx(ctx, "not a tx", pubsub.NewRawMessage(ctx, "tx", nil)); !errors.Is(err, pubsub.ErrNoTx) {
		t.Fatalf("unknown tx: %v", err)
	}
}

func TestGroupsAcrossReplicasHandleEachMessageOnce(t *testing.T) {
	name := "t_" + pubsub.NewID()[:12]
	r1 := newNamed(t, name)
	r2 := newNamed(t, name)
	ctx := context.Background()
	var mu sync.Mutex
	seen := map[string][]string{}
	handler := func(replica string) pubsub.Handler {
		return func(_ context.Context, m *pubsub.RawMessage) error {
			mu.Lock()
			seen[string(m.Payload)] = append(seen[string(m.Payload)], replica)
			mu.Unlock()
			return nil
		}
	}
	for _, r := range []struct {
		b    *Broker
		name string
	}{{r1, "r1"}, {r2, "r2"}} {
		for i := range 2 {
			c, err := pubsub.SubscribeRaw(ctx, r.b, "orders.paid", handler(fmt.Sprint(r.name, "-", i)), pubsub.WithGroup("billing"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(c)
		}
	}
	const n = 60
	for i := range n {
		if err := pubsub.PublishRaw(ctx, r1, "orders.paid", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		mu.Lock()
		got := len(seen)
		mu.Unlock()
		if got == n || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	replicas := map[string]bool{}
	for p, who := range seen {
		if len(who) != 1 {
			t.Fatalf("message %s handled by %v", p, who)
		}
		replicas[who[0][:2]] = true
	}
	if len(seen) != n {
		t.Fatalf("handled %d of %d", len(seen), n)
	}
	if !replicas["r1"] || !replicas["r2"] {
		t.Logf("all messages went to one replica: %v", replicas)
	}
}

func TestGroupDeliveryFailsForGoodAfterMaxAttempts(t *testing.T) {
	b := newBroker(t, WithMaxAttempts(2), WithRetryDelay(10*time.Millisecond))
	ctx := context.Background()
	var n atomic.Int32
	c, err := pubsub.SubscribeRaw(ctx, b, "bad", func(context.Context, *pubsub.RawMessage) error {
		n.Add(1)
		return errors.New("always")
	}, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer c()
	pubsub.PublishRaw(ctx, b, "bad", []byte("x"))
	deadline := time.Now().Add(10 * time.Second)
	var failed int
	for time.Now().Before(deadline) {
		b.pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s WHERE failed_at IS NOT NULL AND last_error = 'always'`, b.deliveriesSQL())).Scan(&failed)
		if failed == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(1200 * time.Millisecond)
	if failed != 1 || n.Load() != 2 {
		t.Fatalf("failed rows %d, attempts %d", failed, n.Load())
	}
	if _, err := b.Prune(ctx, -time.Hour); err != nil {
		t.Fatal(err)
	}
	var left int
	b.pool.QueryRow(ctx, fmt.Sprintf(`SELECT count(*) FROM %s`, b.eventsSQL())).Scan(&left)
	if left != 0 {
		t.Fatalf("%d events left after prune", left)
	}
}

func TestPruneKeepsMessagesAGroupHasNotHandled(t *testing.T) {
	b := newBroker(t)
	ctx := context.Background()
	c, err := pubsub.SubscribeRaw(ctx, b, "later", func(context.Context, *pubsub.RawMessage) error { return nil }, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	c()
	time.Sleep(50 * time.Millisecond)
	pubsub.PublishRaw(ctx, b, "later", []byte("pending"))
	pubsub.PublishRaw(ctx, b, "nobody", []byte("gone"))
	n, err := b.Prune(ctx, -time.Hour)
	if err != nil || n != 1 {
		t.Fatalf("pruned %d, %v", n, err)
	}
	got := make(chan string, 1)
	c2, err := pubsub.SubscribeRaw(ctx, b, "later", func(_ context.Context, m *pubsub.RawMessage) error { got <- string(m.Payload); return nil }, pubsub.WithGroup("g"))
	if err != nil {
		t.Fatal(err)
	}
	defer c2()
	select {
	case p := <-got:
		if p != "pending" {
			t.Fatal(p)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("group lost its pending message")
	}
	if err := b.DeleteGroup(ctx, "later", "g"); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradesAPgnotifyTable(t *testing.T) {
	d := dsn(t)
	name := "t_" + pubsub.NewID()[:12]
	conn, err := pgx.Connect(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), fmt.Sprintf(`CREATE TABLE %s (seq BIGSERIAL PRIMARY KEY, id TEXT NOT NULL, topic TEXT NOT NULL,
		payload BYTEA NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now())`, ident(name))); err != nil {
		t.Fatal(err)
	}
	b := newNamed(t, name)
	ch := make(chan *pubsub.RawMessage, 1)
	c, err := b.Subscribe(context.Background(), "x", func(_ context.Context, m *pubsub.RawMessage) error { ch <- m; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer c()
	pubsub.PublishRaw(context.Background(), b, "x", []byte("hi"), pubsub.WithMeta("k", "v"))
	select {
	case m := <-ch:
		if string(m.Payload) != "hi" || m.Meta["k"] != "v" {
			t.Fatalf("%+v", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout")
	}
}

func TestOutboxOnPostgres(t *testing.T) {
	d := dsn(t)
	db := stdlib.OpenDB(*mustConnConfig(t, d))
	defer db.Close()
	ctx := context.Background()
	bus := pubsub.NewBus(pubsub.Memory(), pubsub.WithOutbox(db, pubsub.WithOutboxInterval(20*time.Millisecond)))
	defer bus.Close()
	ch := make(chan string, 2)
	c, _ := pubsub.SubscribeRaw(ctx, bus, "ob", func(_ context.Context, m *pubsub.RawMessage) error { ch <- string(m.Payload); return nil })
	defer c()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := pubsub.PublishRawTx(ctx, bus, tx, "ob", []byte("relayed")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got != "relayed" {
			t.Fatal(got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("outbox row was not relayed")
	}
}

func TestLazyStart(t *testing.T) {
	d := dsn(t)
	name := "t_" + pubsub.NewID()[:12]
	b := New(d, WithTable(name), WithChannel(name))
	ch := make(chan string, 1)
	cancel, err := b.Subscribe(context.Background(), "x", func(_ context.Context, m *pubsub.RawMessage) error { ch <- string(m.Payload); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	defer dropTables(b)
	if err := pubsub.PublishRaw(context.Background(), b, "x", []byte("hi")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got != "hi" {
			t.Fatal(got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout")
	}
	dropTables(b)
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pubsub.PublishRaw(context.Background(), b, "x", nil); err == nil {
		t.Fatal("publish after close succeeded")
	}
}

func TestLargePayload(t *testing.T) {
	b := newBroker(t)
	big := []byte(strings.Repeat("0123456789abcdef", 4096*4))
	ch := make(chan []byte, 1)
	cancel, err := b.Subscribe(context.Background(), "big", func(_ context.Context, m *pubsub.RawMessage) error { ch <- m.Payload; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := pubsub.PublishRaw(context.Background(), b, "big", big); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if string(got) != string(big) {
			t.Fatalf("payload mismatch (%d bytes)", len(got))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("timeout")
	}
}

func TestReconnectCatchUp(t *testing.T) {
	b := newBroker(t, WithReconnectDelay(1500*time.Millisecond))
	ctx := context.Background()
	ch := make(chan string, 64)
	cancel, err := b.Subscribe(ctx, "r", func(_ context.Context, m *pubsub.RawMessage) error { ch <- string(m.Payload); return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	if err := pubsub.PublishRaw(ctx, b, "r", []byte("0")); err != nil {
		t.Fatal(err)
	}
	if got := <-ch; got != "0" {
		t.Fatal(got)
	}
	tag, err := b.pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND query LIKE 'LISTEN%' AND query LIKE '%' || $1 || '%'`, b.channel)
	if err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("terminate listener: %v rows=%d", err, tag.RowsAffected())
	}
	for i := 1; i <= 5; i++ {
		if err := pubsub.PublishRaw(ctx, b, "r", []byte(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 5; i++ {
		select {
		case got := <-ch:
			if got != fmt.Sprint(i) {
				t.Fatalf("got %q want %d", got, i)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("missed event %d", i)
		}
	}
	select {
	case got := <-ch:
		t.Fatalf("duplicate %q", got)
	case <-time.After(300 * time.Millisecond):
	}
}

// firingCtx reports cancellation as soon as Subscribe registers its
// AfterFunc, as a context canceled during registration would.
type firingCtx struct {
	context.Context
	done  chan struct{}
	fired atomic.Bool
}

func newFiringCtx() *firingCtx {
	return &firingCtx{Context: context.Background(), done: make(chan struct{})}
}

func (c *firingCtx) Done() <-chan struct{} { return c.done }

func (c *firingCtx) Err() error {
	if c.fired.Load() {
		return context.Canceled
	}
	return nil
}

func (c *firingCtx) AfterFunc(f func()) func() bool {
	pcs := make([]uintptr, 16)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		fr, more := frames.Next()
		if !strings.HasPrefix(fr.Function, "context.") {
			if strings.Contains(fr.Function, ").subscribe") {
				c.fired.Store(true)
				go f()
				return func() bool { return false }
			}
			break
		}
		if !more {
			break
		}
	}
	return func() bool { return true }
}

func TestSubscribeConcurrentCancelNoRace(t *testing.T) {
	b := newBroker(t)
	noop := func(context.Context, *pubsub.RawMessage) error { return nil }
	for i := 0; i < 500; i++ {
		cancel, err := b.Subscribe(newFiringCtx(), "race", noop)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Millisecond)
		cancel()
	}
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				ctx, cancelCtx := context.WithCancel(context.Background())
				go cancelCtx()
				cancel, err := b.Subscribe(ctx, "race", noop)
				if err == nil {
					cancel()
					cancel()
				}
				cancelCtx()
			}
		}()
	}
	wg.Wait()
}
