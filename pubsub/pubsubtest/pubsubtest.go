// Package pubsubtest is the conformance suite every pubsub.Broker must
// pass. Delivery is awaited with timeouts so distributed brokers pass as
// well as in-process ones. Consumer group, pattern, and transaction cases
// run when pubsub.Capabilities reports them.
package pubsubtest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/pubsub"
)

const wait = 15 * time.Second

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private|dsn|nkey|seed`)

// TxFunc begins a transaction the broker can publish in and returns it
// with its commit and rollback.
type TxFunc func(t *testing.T, b pubsub.Broker) (tx any, commit, rollback func() error)

type suite struct {
	tx TxFunc
}

// Option configures RunDriverSuite.
type Option func(*suite)

// WithTx enables the PublishTx cases with transactions from fn.
func WithTx(fn TxFunc) Option { return func(s *suite) { s.tx = fn } }

// RunDriverSuite runs the suite. newBroker must return a started broker
// with its own isolated state, and register any cleanup with t.Cleanup.
// Consumer group retry cases expect a failed delivery to come back within
// a few seconds.
func RunDriverSuite(t *testing.T, newBroker func(t *testing.T) pubsub.Broker, opts ...Option) {
	t.Helper()
	var s suite
	for _, o := range opts {
		o(&s)
	}
	cases := []struct {
		name string
		fn   func(*testing.T, pubsub.Broker)
	}{
		{"FanOut", fanOut},
		{"TopicIsolation", topicIsolation},
		{"PerSubscriberOrder", perSubscriberOrder},
		{"CancelIdempotentAndStops", cancelIdempotent},
		{"CancelFromInsideCallback", cancelFromCallback},
		{"ContextCancelCleansUp", contextCancel},
		{"Envelope", envelope},
		{"TypedTopic", typedTopic},
		{"DecodeErrorHook", decodeErrorHook},
		{"RecoverMiddleware", recoverMiddleware},
		{"BusObserver", busObserver},
		{"Describe", describe},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { c.fn(t, newBroker(t)) })
	}
	t.Run("Groups", func(t *testing.T) {
		if !slices.Contains(pubsub.Capabilities(newBroker(t)), pubsub.CapGroups) {
			t.Skip("broker has no consumer groups")
		}
		t.Run("CompetingConsumers", func(t *testing.T) { competingConsumers(t, newBroker(t)) })
		t.Run("Redelivery", func(t *testing.T) { groupRedelivery(t, newBroker(t)) })
	})
	t.Run("Patterns", func(t *testing.T) {
		if !slices.Contains(pubsub.Capabilities(newBroker(t)), pubsub.CapPatterns) {
			t.Skip("broker has no patterns")
		}
		patterns(t, newBroker(t))
	})
	t.Run("Tx", func(t *testing.T) {
		b := newBroker(t)
		if !slices.Contains(pubsub.Capabilities(b), pubsub.CapTx) || s.tx == nil {
			t.Skip("broker has no transactional publish, or no WithTx")
		}
		txCommitRollback(t, b, s.tx)
	})
}

func recv[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(wait):
		t.Fatal("timed out waiting for message")
		panic("unreachable")
	}
}

func quiet[T any](t *testing.T, ch <-chan T, d time.Duration) {
	t.Helper()
	select {
	case v := <-ch:
		t.Fatalf("unexpected extra message %v", v)
	case <-time.After(d):
	}
}

func payloads(ch chan string) pubsub.Handler {
	return func(_ context.Context, m *pubsub.RawMessage) error {
		ch <- string(m.Payload)
		return nil
	}
}

func subscribe(t *testing.T, ctx context.Context, b pubsub.Broker, topic string, fn pubsub.Handler, opts ...pubsub.SubscribeOption) func() {
	t.Helper()
	cancel, err := pubsub.SubscribeRaw(ctx, b, topic, fn, opts...)
	if err != nil {
		t.Fatalf("subscribe %q: %v", topic, err)
	}
	t.Cleanup(cancel)
	return cancel
}

func publish(t *testing.T, b pubsub.Broker, topic, payload string, opts ...pubsub.PublishOption) {
	t.Helper()
	if err := pubsub.PublishRaw(context.Background(), b, topic, []byte(payload), opts...); err != nil {
		t.Fatalf("publish %q: %v", topic, err)
	}
}

func fanOut(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	chs := make([]chan string, 3)
	for i := range chs {
		chs[i] = make(chan string, 16)
		subscribe(t, ctx, b, "fan", payloads(chs[i]))
	}
	publish(t, b, "fan", "hello")
	for i, ch := range chs {
		if got := recv(t, ch); got != "hello" {
			t.Fatalf("subscriber %d got %q", i, got)
		}
	}
}

func topicIsolation(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	a, other := make(chan string, 16), make(chan string, 16)
	subscribe(t, ctx, b, "iso.a", payloads(a))
	subscribe(t, ctx, b, "iso.b", payloads(other))
	publish(t, b, "iso.b", "for-b")
	publish(t, b, "iso.a", "for-a")
	if got := recv(t, a); got != "for-a" {
		t.Fatalf("topic a got %q", got)
	}
	if got := recv(t, other); got != "for-b" {
		t.Fatalf("topic b got %q", got)
	}
	quiet(t, a, 100*time.Millisecond)
	quiet(t, other, 10*time.Millisecond)
}

func perSubscriberOrder(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	const n = 50
	chs := [2]chan string{make(chan string, n), make(chan string, n)}
	for _, ch := range chs {
		subscribe(t, ctx, b, "order", payloads(ch))
	}
	for i := range n {
		publish(t, b, "order", fmt.Sprint(i))
	}
	for s, ch := range chs {
		for i := range n {
			if got := recv(t, ch); got != fmt.Sprint(i) {
				t.Fatalf("subscriber %d: got %q want %d", s, got, i)
			}
		}
	}
}

func cancelIdempotent(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	var n atomic.Int32
	cancel := subscribe(t, ctx, b, "cancel", func(context.Context, *pubsub.RawMessage) error { n.Add(1); return nil })
	cancel()
	cancel()
	sentinel := make(chan string, 16)
	subscribe(t, ctx, b, "cancel", payloads(sentinel))
	for range 5 {
		publish(t, b, "cancel", "x")
	}
	for range 5 {
		recv(t, sentinel)
	}
	time.Sleep(50 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatalf("delivered %d messages after cancel", n.Load())
	}
}

func cancelFromCallback(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	var cancel func()
	var mu sync.Mutex
	got := make(chan struct{}, 100)
	c, err := b.Subscribe(ctx, "selfcancel", func(context.Context, *pubsub.RawMessage) error {
		mu.Lock()
		c := cancel
		mu.Unlock()
		c()
		got <- struct{}{}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	cancel = c
	mu.Unlock()
	t.Cleanup(c)
	sentinel := make(chan string, 16)
	subscribe(t, ctx, b, "selfcancel", payloads(sentinel))
	publish(t, b, "selfcancel", "a")
	publish(t, b, "selfcancel", "b")
	recv(t, got)
	recv(t, sentinel)
	recv(t, sentinel)
}

func contextCancel(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var n atomic.Int32
	if _, err := b.Subscribe(ctx, "ctx", func(context.Context, *pubsub.RawMessage) error { n.Add(1); return nil }); err != nil {
		t.Fatal(err)
	}
	stop()
	time.Sleep(100 * time.Millisecond)
	sentinel := make(chan string, 16)
	subscribe(t, context.Background(), b, "ctx", payloads(sentinel))
	publish(t, b, "ctx", "x")
	recv(t, sentinel)
	time.Sleep(50 * time.Millisecond)
	if n.Load() != 0 {
		t.Fatal("delivered after context cancel")
	}
	if _, err := b.Subscribe(ctx, "ctx", func(context.Context, *pubsub.RawMessage) error { return nil }); err == nil {
		t.Fatal("Subscribe on canceled context succeeded")
	}
	if err := pubsub.PublishRaw(ctx, b, "ctx", nil); err == nil {
		t.Fatal("Publish on canceled context succeeded")
	}
}

func envelope(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	ch := make(chan *pubsub.RawMessage, 4)
	subscribe(t, ctx, b, "env.topic", func(_ context.Context, m *pubsub.RawMessage) error { ch <- m.Clone(); return nil })
	at := time.Now().UTC().Truncate(time.Millisecond)
	want := &pubsub.RawMessage{
		ID: "msg-42", Topic: "env.topic", Payload: []byte(`{"a":1}`), PublishedAt: at,
		Meta: map[string]string{"tenant": "t1", "kind": "created"}, Trace: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
	}
	if err := b.Publish(ctx, want.Clone()); err != nil {
		t.Fatal(err)
	}
	got := recv(t, ch)
	if got.ID != want.ID || got.Topic != want.Topic || string(got.Payload) != string(want.Payload) || got.Trace != want.Trace {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if !got.PublishedAt.Equal(at) {
		t.Fatalf("PublishedAt = %v, want %v", got.PublishedAt, at)
	}
	if len(got.Meta) != 2 || got.Meta["tenant"] != "t1" || got.Meta["kind"] != "created" {
		t.Fatalf("Meta = %v", got.Meta)
	}
	if got.Group != "" {
		t.Fatalf("broadcast delivery has Group %q", got.Group)
	}

	traced := make(chan string, 1)
	subscribe(t, ctx, b, "env.trace", func(ctx context.Context, m *pubsub.RawMessage) error {
		traced <- pubsub.TraceFromContext(ctx)
		return nil
	})
	if err := pubsub.PublishRaw(pubsub.ContextWithTrace(ctx, "trace-from-ctx"), b, "env.trace", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, traced); got != "trace-from-ctx" {
		t.Fatalf("handler trace = %q", got)
	}
}

type message struct {
	ID    int    `json:"id"`
	Email string `json:"email"`
}

func typedTopic(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	topic := pubsub.NewTopic[message]("typed")
	bound := pubsub.Bind(b, topic)
	ch := make(chan message, 4)
	cancel, err := bound.Subscribe(ctx, func(m message) { ch <- m })
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	watched := make(chan *pubsub.Message[message], 4)
	wcancel, err := bound.Watch(ctx, func(_ context.Context, m *pubsub.Message[message]) error { watched <- m; return nil })
	if err != nil {
		t.Fatal(err)
	}
	defer wcancel()
	if err := bound.Publish(ctx, message{ID: 1, Email: "a@example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := pubsub.Publish(ctx, b, topic, message{ID: 2}, pubsub.WithMeta("k", "v")); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, ch); got.ID != 1 || got.Email != "a@example.com" {
		t.Fatalf("got %+v", got)
	}
	if got := recv(t, ch); got.ID != 2 {
		t.Fatalf("got %+v", got)
	}
	recv(t, watched)
	if got := recv(t, watched); got.Data.ID != 2 || got.Meta["k"] != "v" || got.Topic != "typed" || got.ID == "" {
		t.Fatalf("watched %+v", got)
	}
}

func decodeErrorHook(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	topic := pubsub.NewTopic[message]("decode")
	bad := make(chan *pubsub.RawMessage, 2)
	var hookErr atomic.Value
	good := make(chan message, 2)
	cancel, err := pubsub.Subscribe(ctx, b, topic, func(_ context.Context, m *pubsub.Message[message]) error {
		good <- m.Data
		return nil
	}, pubsub.WithOnDecodeError(func(_ context.Context, m *pubsub.RawMessage, err error) {
		hookErr.Store(err)
		bad <- m.Clone()
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer cancel()
	publish(t, b, "decode", "not json", pubsub.WithID("bad-1"))
	if err := pubsub.Publish(ctx, b, topic, message{ID: 7}); err != nil {
		t.Fatal(err)
	}
	if m := recv(t, bad); m.ID != "bad-1" || string(m.Payload) != "not json" {
		t.Fatalf("hook got %+v", m)
	}
	var derr *pubsub.DecodeError
	if err, _ := hookErr.Load().(error); !errors.As(err, &derr) || derr.Topic != "decode" {
		t.Fatalf("hook error = %v", hookErr.Load())
	}
	if got := recv(t, good); got.ID != 7 {
		t.Fatalf("got %+v", got)
	}
}

func recoverMiddleware(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	ch := make(chan string, 4)
	subscribe(t, ctx, b, "panics", func(_ context.Context, m *pubsub.RawMessage) error {
		if string(m.Payload) == "boom" {
			panic("boom")
		}
		ch <- string(m.Payload)
		return nil
	}, pubsub.WithMiddleware(pubsub.Recover()))
	publish(t, b, "panics", "boom")
	publish(t, b, "panics", "after")
	if got := recv(t, ch); got != "after" {
		t.Fatalf("got %q", got)
	}
}

func busObserver(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	var mu sync.Mutex
	var recs []pubsub.EventRecord
	bus := pubsub.NewBus(b, pubsub.WithObserver(func(r pubsub.EventRecord) {
		mu.Lock()
		recs = append(recs, r)
		mu.Unlock()
	}))
	failed := errors.New("handler failed")
	ch := make(chan string, 4)
	subscribe(t, ctx, bus, "observed", func(_ context.Context, m *pubsub.RawMessage) error {
		ch <- string(m.Payload)
		return failed
	})
	publish(t, bus, "observed", "x", pubsub.WithID("obs-1"))
	recv(t, ch)
	deadline := time.Now().Add(wait)
	for {
		mu.Lock()
		var pub, del *pubsub.EventRecord
		for i := range recs {
			switch r := &recs[i]; {
			case r.Kind == pubsub.EventPublish && r.ID == "obs-1":
				pub = r
			case r.Kind == pubsub.EventDeliver && r.ID == "obs-1":
				del = r
			}
		}
		mu.Unlock()
		if pub != nil && del != nil {
			if pub.Subscribers != 1 || pub.Err != nil || string(pub.Payload) != "x" {
				t.Fatalf("publish record %+v", *pub)
			}
			if !errors.Is(del.Err, failed) || del.Topic != "observed" {
				t.Fatalf("deliver record %+v", *del)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("records %+v", recs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if subs := bus.Subscriptions(); len(subs) != 1 || subs[0].Topic != "observed" || subs[0].Count != 1 {
		t.Fatalf("Subscriptions = %+v", subs)
	}
	if d := bus.Describe(); !slices.Contains(d.Topics, "observed") {
		t.Fatalf("Describe().Topics = %v", d.Topics)
	}
}

func describe(t *testing.T, b pubsub.Broker) {
	t.Helper()

	d := b.Describe()
	if d.Provider == "" {
		t.Fatal("empty provider")
	}
	for k, v := range d.Settings {
		if sensitive.MatchString(k) && v != pubsub.Redacted && v != "" {
			t.Fatalf("setting %q is not redacted: %q", k, v)
		}
	}
}

// collector records payloads by handler, safe for concurrent use.
type collector struct {
	mu   sync.Mutex
	seen map[string][]string
}

func (c *collector) handler(name string, groupWant string) pubsub.Handler {
	return func(_ context.Context, m *pubsub.RawMessage) error {
		if m.Group != groupWant {
			return fmt.Errorf("delivery to %s has Group %q, want %q", name, m.Group, groupWant)
		}
		c.mu.Lock()
		c.seen[name] = append(c.seen[name], string(m.Payload))
		c.mu.Unlock()
		return nil
	}
}

func (c *collector) snapshot() map[string][]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string][]string{}
	for k, v := range c.seen {
		out[k] = slices.Clone(v)
	}
	return out
}

func competingConsumers(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	c := &collector{seen: map[string][]string{}}
	subscribe(t, ctx, b, "jobs.created", c.handler("g1", "billing"), pubsub.WithGroup("billing"))
	subscribe(t, ctx, b, "jobs.created", c.handler("g2", "billing"), pubsub.WithGroup("billing"))
	subscribe(t, ctx, b, "jobs.created", c.handler("h1", "audit"), pubsub.WithGroup("audit"))
	const n = 20
	for i := range n {
		publish(t, b, "jobs.created", fmt.Sprint(i))
	}
	publish(t, b, "jobs.other", "ignored")
	deadline := time.Now().Add(wait)
	for {
		s := c.snapshot()
		billing := append(slices.Clone(s["g1"]), s["g2"]...)
		if len(billing) >= n && len(s["h1"]) >= n {
			time.Sleep(300 * time.Millisecond)
			s = c.snapshot()
			billing = append(slices.Clone(s["g1"]), s["g2"]...)
			slices.Sort(billing)
			audit := slices.Clone(s["h1"])
			slices.Sort(audit)
			var want []string
			for i := range n {
				want = append(want, fmt.Sprint(i))
			}
			slices.Sort(want)
			if !slices.Equal(billing, want) {
				t.Fatalf("billing group handled %v, want each of %v once", billing, want)
			}
			if !slices.Equal(audit, want) {
				t.Fatalf("audit group handled %v, want each of %v once", audit, want)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %v", s)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func groupRedelivery(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	var mu sync.Mutex
	attempts := map[string]int{}
	done := make(chan string, 4)
	subscribe(t, ctx, b, "retry.me", func(_ context.Context, m *pubsub.RawMessage) error {
		mu.Lock()
		attempts[m.ID]++
		n := attempts[m.ID]
		mu.Unlock()
		if n == 1 {
			return errors.New("first attempt fails")
		}
		done <- m.ID
		return nil
	}, pubsub.WithGroup("workers"))
	publish(t, b, "retry.me", "x", pubsub.WithID("retry-1"))
	if id := recv(t, done); id != "retry-1" {
		t.Fatalf("got %q", id)
	}
	quiet(t, done, 300*time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if attempts["retry-1"] != 2 {
		t.Fatalf("attempts = %d, want 2", attempts["retry-1"])
	}
}

func patterns(t *testing.T, b pubsub.Broker) {
	t.Helper()

	ctx := context.Background()
	one, many := make(chan string, 8), make(chan string, 8)
	for _, s := range []struct {
		pattern string
		ch      chan string
	}{{"orders.*", one}, {"orders.>", many}} {
		cancel, err := pubsub.SubscribePatternRaw(ctx, b, s.pattern, func(_ context.Context, m *pubsub.RawMessage) error {
			s.ch <- m.Topic
			return nil
		})
		if err != nil {
			t.Fatalf("subscribe %q: %v", s.pattern, err)
		}
		t.Cleanup(cancel)
	}
	if _, err := pubsub.SubscribePatternRaw(ctx, b, "orders.>.x", func(context.Context, *pubsub.RawMessage) error { return nil }); err == nil {
		t.Fatal("invalid pattern accepted")
	}
	typed := make(chan int, 2)
	tcancel, err := pubsub.SubscribePattern(ctx, b, "orders.*", func(_ context.Context, m *pubsub.Message[message]) error {
		typed <- m.Data.ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tcancel)
	publish(t, b, "billing.created", `{"id":1}`)
	publish(t, b, "orders", `{"id":2}`)
	publish(t, b, "orders.created", `{"id":3}`)
	publish(t, b, "orders.eu.created", `{"id":4}`)
	if got := recv(t, one); got != "orders.created" {
		t.Fatalf("orders.* got %q", got)
	}
	if got := recv(t, many); got != "orders.created" {
		t.Fatalf("orders.> got %q", got)
	}
	if got := recv(t, many); got != "orders.eu.created" {
		t.Fatalf("orders.> got %q", got)
	}
	if got := recv(t, typed); got != 3 {
		t.Fatalf("typed got %d", got)
	}
	quiet(t, one, 200*time.Millisecond)
	quiet(t, many, 10*time.Millisecond)
}

func txCommitRollback(t *testing.T, b pubsub.Broker, begin TxFunc) {
	t.Helper()

	ctx := context.Background()
	topic := pubsub.NewTopic[message]("tx.events")
	ch := make(chan int, 4)
	cancel, err := pubsub.Subscribe(ctx, b, topic, func(_ context.Context, m *pubsub.Message[message]) error {
		ch <- m.Data.ID
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cancel)

	tx, _, rollback := begin(t, b)
	if err := pubsub.PublishTx(ctx, b, tx, topic, message{ID: 1}); err != nil {
		t.Fatal(err)
	}
	if err := rollback(); err != nil {
		t.Fatal(err)
	}
	tx, commit, _ := begin(t, b)
	if err := pubsub.PublishTx(ctx, b, tx, topic, message{ID: 2}); err != nil {
		t.Fatal(err)
	}
	quiet(t, ch, 200*time.Millisecond)
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, ch); got != 2 {
		t.Fatalf("got %d, want the committed message 2", got)
	}
	quiet(t, ch, 300*time.Millisecond)
	if err := pubsub.PublishTx(ctx, b, struct{}{}, topic, message{ID: 3}); !errors.Is(err, pubsub.ErrNoTx) {
		t.Fatalf("PublishTx with an unknown tx = %v, want ErrNoTx", err)
	}
}
