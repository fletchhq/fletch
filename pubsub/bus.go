package pubsub

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// EventKind says what an EventRecord records.
type EventKind string

const (
	// EventPublish means a message was published, or stored in the outbox when
	// Tx is set. Err is the broker's error.
	EventPublish EventKind = "publish"
	// EventDeliver means a subscription's handler ran. Err is its error.
	EventDeliver EventKind = "deliver"
	// EventDecodeError means a typed subscription could not decode a message.
	EventDecodeError EventKind = "decode_error"
	// EventSubscribe means a subscription started.
	EventSubscribe EventKind = "subscribe"
	// EventUnsubscribe means a subscription ended.
	EventUnsubscribe EventKind = "unsubscribe"
)

// EventRecord is what a Bus reports to its observers. Payload and Meta are
// copies the observer may keep.
type EventRecord struct {
	Kind    EventKind
	Time    time.Time
	Topic   string
	Pattern string
	Group   string
	ID      string
	Payload []byte
	Meta    map[string]string
	Trace   string
	// Duration is how long the publish or the handler took.
	Duration time.Duration
	Err      error
	// Subscribers is the number of this Bus's subscriptions that match
	// Topic (a consumer group counts once): after the change for
	// EventSubscribe and EventUnsubscribe, at publish time for
	// EventPublish.
	Subscribers int
	// Tx is set when the message was published inside a transaction.
	Tx bool
}

// SubscriptionInfo counts a Bus's live subscriptions with the same topic
// or pattern and group.
type SubscriptionInfo struct {
	Topic   string `json:"topic,omitempty"`
	Pattern string `json:"pattern,omitempty"`
	Group   string `json:"group,omitempty"`
	Count   int    `json:"count"`
}

// BusOption configures a Bus.
type BusOption func(*Bus)

// Use adds middleware around every handler subscribed through the Bus; the
// first middleware is outermost.
func Use(mw ...Middleware) BusOption {
	return func(b *Bus) { b.mw = append(b.mw, mw...) }
}

// WithObserver adds an observer; see Bus.Observe.
func WithObserver(fn func(EventRecord)) BusOption {
	return func(b *Bus) {
		if fn != nil {
			b.observers = append(b.observers, observer{id: b.nextObs, fn: fn})
			b.nextObs++
		}
	}
}

// WithTraceInjector sets how a published message gets its trace context
// when the publisher did not set one, such as from the OpenTelemetry span
// in ctx. Without it the trace comes from ContextWithTrace.
func WithTraceInjector(fn func(ctx context.Context) string) BusOption {
	return func(b *Bus) { b.inject = fn }
}

// WithTraceExtractor sets how a handler's context gets a delivered
// message's trace context, such as by starting a child span.
func WithTraceExtractor(fn func(ctx context.Context, trace string) context.Context) BusOption {
	return func(b *Bus) { b.extract = fn }
}

// WithOutbox makes PublishTx work with any broker: when the broker cannot
// publish in a *sql.Tx itself, the message is stored in an outbox table in
// the transaction and a relay publishes it after commit, at least once.
// db is the database the transactions belong to (SQLite or Postgres). On
// Postgres the first PublishTx creates the table on another connection
// from db, so db needs a free connection then, or create the table ahead
// with OutboxSchemaSQL.
func WithOutbox(db *sql.DB, opts ...OutboxOption) BusOption {
	return func(b *Bus) { b.outbox = newOutbox(db, opts) }
}

type observer struct {
	id int
	fn func(EventRecord)
}

type busSub struct{ topic, pattern, group string }

// Bus wraps a Broker with middleware, trace hooks, observers, and an
// optional outbox. It is a Broker, and implements GroupDriver,
// PatternDriver, and TxDriver by passing them on; they return
// ErrUnsupported (or ErrNoTx) when the broker underneath lacks them.
type Bus struct {
	inner   Broker
	mw      []Middleware
	inject  func(context.Context) string
	extract func(context.Context, string) context.Context
	outbox  *outbox

	mu        sync.Mutex
	observers []observer
	nextObs   int
	subs      map[*busSub]struct{}

	relayMu     sync.Mutex
	relayCancel context.CancelFunc
	relayDone   chan struct{}
	relayClosed bool
}

var (
	_ Broker        = (*Bus)(nil)
	_ GroupDriver   = (*Bus)(nil)
	_ PatternDriver = (*Bus)(nil)
	_ TxDriver      = (*Bus)(nil)
)

// NewBus wraps b. It does no I/O.
func NewBus(b Broker, opts ...BusOption) *Bus {
	bus := &Bus{inner: b, subs: map[*busSub]struct{}{}}
	for _, o := range opts {
		o(bus)
	}
	return bus
}

// Unwrap returns the broker the Bus wraps.
func (b *Bus) Unwrap() Broker { return b.inner }

// Observe calls fn with every EventRecord until remove is called. fn runs
// on the publishing or delivering goroutine and must not block.
func (b *Bus) Observe(fn func(EventRecord)) (remove func()) {
	b.mu.Lock()
	id := b.nextObs
	b.nextObs++
	b.observers = append(b.observers, observer{id: id, fn: fn})
	b.mu.Unlock()
	return func() {
		b.mu.Lock()
		b.observers = slices.DeleteFunc(b.observers, func(o observer) bool { return o.id == id })
		b.mu.Unlock()
	}
}

func (b *Bus) observing() []observer {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.observers) == 0 {
		return nil
	}
	return slices.Clone(b.observers)
}

func (b *Bus) emit(obs []observer, rec EventRecord) {
	for _, o := range obs {
		o.fn(rec)
	}
}

func messageRecord(kind EventKind, msg *RawMessage) EventRecord {
	c := msg.Clone()
	return EventRecord{Kind: kind, Time: time.Now(), Topic: c.Topic, Group: c.Group, ID: c.ID, Payload: c.Payload, Meta: c.Meta, Trace: c.Trace}
}

// countLocked counts subscriptions matching topic; groups count once.
func (b *Bus) countLocked(topic string) int {
	n := 0
	groups := map[string]bool{}
	for s := range b.subs {
		switch {
		case s.pattern != "":
			if MatchPattern(s.pattern, topic) {
				n++
			}
		case s.topic != topic:
		case s.group == "":
			n++
		case !groups[s.group]:
			groups[s.group] = true
			n++
		}
	}
	return n
}

func (b *Bus) prepare(ctx context.Context, msg *RawMessage) {
	if msg.Trace == "" && b.inject != nil {
		msg.Trace = b.inject(ctx)
	}
}

// Publish passes msg to the broker.
func (b *Bus) Publish(ctx context.Context, msg *RawMessage) error {
	b.prepare(ctx, msg)
	start := time.Now()
	err := b.inner.Publish(ctx, msg)
	b.recordPublish(msg, start, err, false)
	return err
}

func (b *Bus) recordPublish(msg *RawMessage, start time.Time, err error, tx bool) {
	obs := b.observing()
	if obs == nil {
		return
	}
	rec := messageRecord(EventPublish, msg)
	rec.Duration, rec.Err, rec.Tx = time.Since(start), err, tx
	b.mu.Lock()
	rec.Subscribers = b.countLocked(msg.Topic)
	b.mu.Unlock()
	b.emit(obs, rec)
}

// PublishTx publishes msg inside tx with the broker's own TxDriver when it
// takes tx, else through the outbox when tx is a *sql.Tx (or has StdTx)
// and the Bus has one.
func (b *Bus) PublishTx(ctx context.Context, tx any, msg *RawMessage) error {
	b.prepare(ctx, msg)
	start := time.Now()
	err := ErrNoTx
	if td, ok := b.inner.(TxDriver); ok {
		err = td.PublishTx(ctx, tx, msg)
	}
	if errors.Is(err, ErrNoTx) && b.outbox != nil {
		if stx, ok := StdTx(tx); ok {
			err = b.outbox.insert(ctx, stx, msg)
			if err == nil {
				b.startRelay()
			}
		}
	}
	if !errors.Is(err, ErrNoTx) {
		b.recordPublish(msg, start, err, true)
	}
	return err
}

// Subscribe subscribes to topic through the Bus.
func (b *Bus) Subscribe(ctx context.Context, topic string, fn Handler) (func(), error) {
	return b.subscribe(ctx, &busSub{topic: topic}, fn, func(h Handler) (func(), error) {
		return b.inner.Subscribe(ctx, topic, h)
	})
}

// SubscribeGroup joins group on topic through the Bus.
func (b *Bus) SubscribeGroup(ctx context.Context, topic, group string, fn Handler) (func(), error) {
	gd, ok := b.inner.(GroupDriver)
	if !ok {
		return nil, fmt.Errorf("%w: consumer groups (%s)", ErrUnsupported, b.inner.Describe().Provider)
	}
	return b.subscribe(ctx, &busSub{topic: topic, group: group}, fn, func(h Handler) (func(), error) {
		return gd.SubscribeGroup(ctx, topic, group, h)
	})
}

// SubscribePattern subscribes to pattern through the Bus.
func (b *Bus) SubscribePattern(ctx context.Context, pattern string, fn Handler) (func(), error) {
	pd, ok := b.inner.(PatternDriver)
	if !ok {
		return nil, fmt.Errorf("%w: patterns (%s)", ErrUnsupported, b.inner.Describe().Provider)
	}
	return b.subscribe(ctx, &busSub{pattern: pattern}, fn, func(h Handler) (func(), error) {
		return pd.SubscribePattern(ctx, pattern, h)
	})
}

func (b *Bus) subscribe(ctx context.Context, sub *busSub, fn Handler, start func(Handler) (func(), error)) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	cancel, err := start(b.wrap(sub, Chain(fn, b.mw...)))
	if err != nil {
		return nil, err
	}
	b.mu.Lock()
	b.subs[sub] = struct{}{}
	b.mu.Unlock()
	b.recordSub(EventSubscribe, sub)

	var once sync.Once
	forget := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, sub)
			b.mu.Unlock()
			b.recordSub(EventUnsubscribe, sub)
		})
	}
	stop := context.AfterFunc(ctx, forget)
	return func() {
		stop()
		cancel()
		forget()
	}, nil
}

func (b *Bus) recordSub(kind EventKind, sub *busSub) {
	obs := b.observing()
	if obs == nil {
		return
	}
	rec := EventRecord{Kind: kind, Time: time.Now(), Topic: sub.topic, Pattern: sub.pattern, Group: sub.group}
	b.mu.Lock()
	if sub.pattern == "" {
		rec.Subscribers = b.countLocked(sub.topic)
	} else {
		for s := range b.subs {
			if s.pattern == sub.pattern {
				rec.Subscribers++
			}
		}
	}
	b.mu.Unlock()
	b.emit(obs, rec)
}

func (b *Bus) wrap(sub *busSub, h Handler) Handler {
	return func(ctx context.Context, msg *RawMessage) error {
		if b.extract != nil && msg.Trace != "" {
			ctx = b.extract(ctx, msg.Trace)
		}
		var decodeErr error
		ctx = withDecodeReporter(ctx, func(_ *RawMessage, err error) { decodeErr = err })
		start := time.Now()
		err := h(ctx, msg)
		if obs := b.observing(); obs != nil {
			kind := EventDeliver
			if decodeErr != nil {
				kind, err = EventDecodeError, decodeErr
			}
			rec := messageRecord(kind, msg)
			rec.Pattern, rec.Duration, rec.Err = sub.pattern, time.Since(start), err
			if rec.Group == "" {
				rec.Group = sub.group
			}
			b.emit(obs, rec)
		}
		if decodeErr != nil {
			return nil
		}
		return err
	}
}

// Subscriptions lists the Bus's live subscriptions, sorted.
func (b *Bus) Subscriptions() []SubscriptionInfo {
	b.mu.Lock()
	counts := map[SubscriptionInfo]int{}
	for s := range b.subs {
		counts[SubscriptionInfo{Topic: s.topic, Pattern: s.pattern, Group: s.group}]++
	}
	b.mu.Unlock()
	out := make([]SubscriptionInfo, 0, len(counts))
	for k, n := range counts {
		k.Count = n
		out = append(out, k)
	}
	slices.SortFunc(out, func(x, y SubscriptionInfo) int {
		return cmp.Or(cmp.Compare(x.Topic, y.Topic), cmp.Compare(x.Pattern, y.Pattern), cmp.Compare(x.Group, y.Group))
	})
	return out
}

func (b *Bus) capabilities() []string {
	caps := Capabilities(b.inner)
	if b.outbox != nil {
		if !slices.Contains(caps, CapTx) {
			caps = append(caps, CapTx)
		}
		caps = append(caps, CapOutbox)
	}
	return caps
}

// Describe reports the broker's description with the Bus's capabilities
// and the topics, patterns, and groups subscribed through it.
func (b *Bus) Describe() Description {
	d := b.inner.Describe()
	d.Capabilities = b.capabilities()
	topics, groups := slices.Clone(d.Topics), slices.Clone(d.Groups)
	for _, s := range b.Subscriptions() {
		name := s.Topic
		if s.Pattern != "" {
			name = s.Pattern
		}
		if !slices.Contains(topics, name) {
			topics = append(topics, name)
		}
		if s.Group != "" && !slices.Contains(groups, s.Group) {
			groups = append(groups, s.Group)
		}
	}
	slices.Sort(topics)
	slices.Sort(groups)
	d.Topics, d.Groups = topics, groups
	return d
}

// RelayOutbox publishes the committed outbox rows once and returns how
// many it published. The relay the Bus runs calls it on an interval.
func (b *Bus) RelayOutbox(ctx context.Context) (int, error) {
	if b.outbox == nil {
		return 0, nil
	}
	return b.outbox.relay(ctx, b.inner.Publish)
}

// Start starts the outbox relay, so rows left by an earlier process are
// published; it also starts on the first PublishTx. Brokers start
// themselves. Start is idempotent and a no-op without an outbox.
func (b *Bus) Start() {
	b.startRelay()
}

func (b *Bus) startRelay() {
	if b.outbox == nil {
		return
	}
	b.relayMu.Lock()
	defer b.relayMu.Unlock()
	if b.relayCancel != nil || b.relayClosed {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.relayCancel, b.relayDone = cancel, make(chan struct{})
	go func() {
		defer close(b.relayDone)
		t := time.NewTicker(b.outbox.interval)
		defer t.Stop()
		for {
			if _, err := b.RelayOutbox(ctx); err != nil && ctx.Err() == nil {
				slog.Default().Warn("pubsub: outbox relay failed", "error", err)
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// Close stops the outbox relay and closes the broker underneath when it is
// an io.Closer.
func (b *Bus) Close() error {
	b.relayMu.Lock()
	b.relayClosed = true
	cancel, done := b.relayCancel, b.relayDone
	b.relayMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	if c, ok := b.inner.(io.Closer); ok {
		return c.Close()
	}
	return nil
}
