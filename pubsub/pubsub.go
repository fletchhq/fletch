// Package pubsub is Fletch's in-app message bus contract with a default
// in-process implementation. It depends on nothing outside the standard
// library. TypedTopic satisfies Live's structural subscription interface
// without importing it.
//
// A Broker delivers messages two ways. A broadcast subscription
// (Subscribe) sees every message published on its topic after it starts.
// A consumer group subscription (Subscribe with WithGroup) shares the
// messages among the group's members, so each message is handled by one
// member of each group, and a handler error has it redelivered later.
package pubsub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// Capability names reported in Description.Capabilities.
const (
	CapGroups   = "groups"
	CapPatterns = "patterns"
	CapTx       = "tx"
	CapOutbox   = "outbox"
)

// Description is what a Broker reports about itself for `fletch ax inspect`
// and the dev dashboard. Settings are already redacted. Topics and Groups
// list the subscriptions the broker, or the Bus around it, knows about.
type Description struct {
	Provider     string            `json:"provider"`
	Settings     map[string]string `json:"settings,omitempty"`
	Capabilities []string          `json:"capabilities,omitempty"`
	Topics       []string          `json:"topics,omitempty"`
	Groups       []string          `json:"groups,omitempty"`
}

// ErrUnsupported is returned when a broker lacks the capability a call
// needs, such as consumer groups or patterns.
var ErrUnsupported = errors.New("pubsub: not supported by this broker")

// ErrNoTx is returned by PublishTx when the broker cannot publish inside
// the given transaction.
var ErrNoTx = errors.New("pubsub: broker cannot publish in this transaction")

// RawMessage is a message as brokers carry it.
type RawMessage struct {
	ID          string            `json:"id"`
	Topic       string            `json:"topic"`
	Payload     []byte            `json:"payload"`
	Meta        map[string]string `json:"meta,omitempty"`
	PublishedAt time.Time         `json:"published_at"`
	Trace       string            `json:"trace,omitempty"`
	// Group is the consumer group a delivery was made to; empty for
	// broadcast deliveries.
	Group string `json:"group,omitempty"`
	// MessageGroupID and DedupID are FIFO hints for brokers that order or
	// deduplicate, such as SNS FIFO topics. Other brokers ignore them.
	MessageGroupID string `json:"message_group_id,omitempty"`
	DedupID        string `json:"dedup_id,omitempty"`
}

// Clone returns a deep copy of m.
func (m *RawMessage) Clone() *RawMessage {
	c := *m
	c.Payload = append([]byte(nil), m.Payload...)
	if m.Meta != nil {
		c.Meta = make(map[string]string, len(m.Meta))
		for k, v := range m.Meta {
			c.Meta[k] = v
		}
	}
	return &c
}

// Message is a decoded message of type T.
type Message[T any] struct {
	Data        T
	ID          string
	Topic       string
	Meta        map[string]string
	PublishedAt time.Time
	Trace       string
	Group       string
}

// Handler handles a raw message. For a consumer group a non-nil error has
// the message redelivered; for a broadcast subscription it is only
// reported.
type Handler func(ctx context.Context, msg *RawMessage) error

// MessageHandler handles a decoded message.
type MessageHandler[T any] func(ctx context.Context, msg *Message[T]) error

// Broker is the driver contract every backend implements. Implementations
// must not do I/O in their constructors.
type Broker interface {
	// Publish delivers msg, whose ID and PublishedAt are set, to the
	// topic's subscribers. It does not wait for them to handle it.
	Publish(ctx context.Context, msg *RawMessage) error
	// Subscribe calls fn for each message published on topic after it
	// returns, one at a time and in publish order, until cancel is called
	// or ctx is done. cancel is safe to call more than once and from
	// inside fn.
	Subscribe(ctx context.Context, topic string, fn Handler) (cancel func(), err error)
	// Describe reports the provider for AX inspection.
	Describe() Description
}

// Driver is another name for Broker, for symmetry with quiver.Driver.
type Driver = Broker

// GroupDriver is implemented by brokers with consumer groups: each
// message on topic is delivered to one member of group, and redelivered
// when the member's handler returns an error. A group exists from its first
// subscription and receives messages published after that.
type GroupDriver interface {
	SubscribeGroup(ctx context.Context, topic, group string, fn Handler) (cancel func(), err error)
}

// PatternDriver is implemented by brokers that subscribe to every topic a
// pattern matches (see MatchPattern), as a broadcast subscription.
type PatternDriver interface {
	SubscribePattern(ctx context.Context, pattern string, fn Handler) (cancel func(), err error)
}

// TxDriver is implemented by brokers that publish inside the caller's
// database transaction, so the message exists only if tx commits. It
// returns ErrNoTx for a tx type it does not take.
type TxDriver interface {
	PublishTx(ctx context.Context, tx any, msg *RawMessage) error
}

// Capabilities lists the optional interfaces b implements and can honour.
// Check it rather than asserting the interfaces: a Bus implements all of
// them and reports only what the broker under it (and its outbox) can do.
func Capabilities(b Broker) []string {
	if bus, ok := b.(*Bus); ok {
		return bus.capabilities()
	}
	var caps []string
	if _, ok := b.(GroupDriver); ok {
		caps = append(caps, CapGroups)
	}
	if _, ok := b.(PatternDriver); ok {
		caps = append(caps, CapPatterns)
	}
	if _, ok := b.(TxDriver); ok {
		caps = append(caps, CapTx)
	}
	return caps
}

// NewID returns a random message ID.
func NewID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}

// PublishOption sets a field of an outgoing message.
type PublishOption func(*RawMessage)

// WithMeta sets the metadata key k to v.
func WithMeta(k, v string) PublishOption {
	return func(m *RawMessage) {
		if m.Meta == nil {
			m.Meta = map[string]string{}
		}
		m.Meta[k] = v
	}
}

// WithID sets the message ID instead of a random one.
func WithID(id string) PublishOption { return func(m *RawMessage) { m.ID = id } }

// WithGroupID sets the FIFO message group (SNS MessageGroupId).
func WithGroupID(id string) PublishOption { return func(m *RawMessage) { m.MessageGroupID = id } }

// WithDedupID sets the FIFO deduplication ID (SNS MessageDeduplicationId,
// NATS Nats-Msg-Id).
func WithDedupID(id string) PublishOption { return func(m *RawMessage) { m.DedupID = id } }

// WithTrace sets the trace context instead of the one in ctx.
func WithTrace(trace string) PublishOption { return func(m *RawMessage) { m.Trace = trace } }

// NewRawMessage builds the message Publish sends: a random ID, the current
// time, and the trace context in ctx, then opts.
func NewRawMessage(ctx context.Context, topic string, payload []byte, opts ...PublishOption) *RawMessage {
	if payload == nil {
		payload = []byte{}
	}
	m := &RawMessage{ID: NewID(), Topic: topic, Payload: payload, PublishedAt: time.Now().UTC(), Trace: TraceFromContext(ctx)}
	for _, o := range opts {
		o(m)
	}
	return m
}

// PublishRaw publishes payload on topic.
func PublishRaw(ctx context.Context, b Broker, topic string, payload []byte, opts ...PublishOption) error {
	return b.Publish(ctx, NewRawMessage(ctx, topic, payload, opts...))
}

// PublishRawTx publishes payload on topic inside tx: a *sql.Tx, a value
// with StdTx() *sql.Tx such as a *nock.Transaction, or a type the broker
// knows, such as pgx.Tx for pubsub/postgres. It returns ErrNoTx when b
// cannot use tx.
func PublishRawTx(ctx context.Context, b Broker, tx any, topic string, payload []byte, opts ...PublishOption) error {
	td, ok := b.(TxDriver)
	if !ok {
		return ErrNoTx
	}
	return td.PublishTx(ctx, tx, NewRawMessage(ctx, topic, payload, opts...))
}

// Topic names a channel that carries values of type T as JSON.
type Topic[T any] struct{ name string }

// NewTopic returns the topic with the given name.
func NewTopic[T any](name string) Topic[T] { return Topic[T]{name: name} }

// Name returns the topic name.
func (t Topic[T]) Name() string { return t.name }

// Publish encodes data as JSON and publishes it on topic.
func Publish[T any](ctx context.Context, b Broker, topic Topic[T], data T, opts ...PublishOption) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("pubsub: encode %q: %w", topic.name, err)
	}
	return PublishRaw(ctx, b, topic.name, payload, opts...)
}

// PublishTx encodes data as JSON and publishes it on topic inside tx; see
// PublishRawTx.
func PublishTx[T any](ctx context.Context, b Broker, tx any, topic Topic[T], data T, opts ...PublishOption) error {
	payload, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("pubsub: encode %q: %w", topic.name, err)
	}
	return PublishRawTx(ctx, b, tx, topic.name, payload, opts...)
}

type subscribeConfig struct {
	group    string
	onDecode func(ctx context.Context, msg *RawMessage, err error)
	mw       []Middleware
}

// SubscribeOption configures a subscription.
type SubscribeOption func(*subscribeConfig)

// WithGroup joins the consumer group name instead of subscribing as a
// broadcast subscriber. The broker must implement GroupDriver.
func WithGroup(name string) SubscribeOption { return func(c *subscribeConfig) { c.group = name } }

// WithOnDecodeError calls fn when a message does not decode as the
// subscription's type. Without it the failure is logged. Either way the
// message counts as handled, since redelivering it cannot succeed.
func WithOnDecodeError(fn func(ctx context.Context, msg *RawMessage, err error)) SubscribeOption {
	return func(c *subscribeConfig) { c.onDecode = fn }
}

// WithMiddleware wraps this subscription's handler; the first middleware
// is outermost.
func WithMiddleware(mw ...Middleware) SubscribeOption {
	return func(c *subscribeConfig) { c.mw = append(c.mw, mw...) }
}

func subscribeSettings(opts []SubscribeOption) subscribeConfig {
	var c subscribeConfig
	for _, o := range opts {
		o(&c)
	}
	return c
}

// SubscribeRaw calls fn for each message on topic; see Broker.Subscribe
// and WithGroup.
func SubscribeRaw(ctx context.Context, b Broker, topic string, fn Handler, opts ...SubscribeOption) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	cfg := subscribeSettings(opts)
	h := withTraceContext(Chain(fn, cfg.mw...))
	if cfg.group == "" {
		return b.Subscribe(ctx, topic, h)
	}
	gd, ok := b.(GroupDriver)
	if !ok {
		return nil, fmt.Errorf("%w: consumer groups (%s)", ErrUnsupported, b.Describe().Provider)
	}
	return gd.SubscribeGroup(ctx, topic, cfg.group, h)
}

// SubscribePatternRaw calls fn for each message on every topic pattern
// matches. Pattern subscriptions are broadcast; WithGroup is not
// supported with them.
func SubscribePatternRaw(ctx context.Context, b Broker, pattern string, fn Handler, opts ...SubscribeOption) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if err := ValidatePattern(pattern); err != nil {
		return nil, err
	}
	cfg := subscribeSettings(opts)
	if cfg.group != "" {
		return nil, fmt.Errorf("%w: consumer groups on patterns", ErrUnsupported)
	}
	pd, ok := b.(PatternDriver)
	if !ok {
		return nil, fmt.Errorf("%w: patterns (%s)", ErrUnsupported, b.Describe().Provider)
	}
	return pd.SubscribePattern(ctx, pattern, withTraceContext(Chain(fn, cfg.mw...)))
}

// Subscribe calls fn with each message on topic decoded as T.
func Subscribe[T any](ctx context.Context, b Broker, topic Topic[T], fn MessageHandler[T], opts ...SubscribeOption) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	return SubscribeRaw(ctx, b, topic.name, decoder(fn, subscribeSettings(opts).onDecode), opts...)
}

// SubscribePattern calls fn with each message on every topic pattern
// matches, decoded as T.
func SubscribePattern[T any](ctx context.Context, b Broker, pattern string, fn MessageHandler[T], opts ...SubscribeOption) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	return SubscribePatternRaw(ctx, b, pattern, decoder(fn, subscribeSettings(opts).onDecode), opts...)
}

// DecodeError is passed to a WithOnDecodeError hook and to observers.
type DecodeError struct {
	Topic string
	Err   error
}

func (e *DecodeError) Error() string {
	return fmt.Sprintf("pubsub: decode %q: %v", e.Topic, e.Err)
}

func (e *DecodeError) Unwrap() error { return e.Err }

func decoder[T any](fn MessageHandler[T], onDecode func(context.Context, *RawMessage, error)) Handler {
	return func(ctx context.Context, raw *RawMessage) error {
		var v T
		if err := json.Unmarshal(raw.Payload, &v); err != nil {
			derr := &DecodeError{Topic: raw.Topic, Err: err}
			reportDecodeError(ctx, raw, derr)
			if onDecode != nil {
				onDecode(ctx, raw, derr)
			} else {
				logDecodeError(ctx, raw, derr)
			}
			return nil
		}
		return fn(ctx, &Message[T]{
			Data: v, ID: raw.ID, Topic: raw.Topic, Meta: raw.Meta,
			PublishedAt: raw.PublishedAt, Trace: raw.Trace, Group: raw.Group,
		})
	}
}

// TypedTopic is a Topic bound to a Broker. Its Publish and Subscribe have
// the shape Live expects of a pub/sub source.
type TypedTopic[T any] struct {
	broker Broker
	topic  Topic[T]
}

// Bind attaches topic to b.
func Bind[T any](b Broker, topic Topic[T]) TypedTopic[T] {
	return TypedTopic[T]{broker: b, topic: topic}
}

// Publish publishes msg on the bound topic.
func (t TypedTopic[T]) Publish(ctx context.Context, msg T) error {
	return Publish(ctx, t.broker, t.topic, msg)
}

// Subscribe calls fn with each message on the bound topic. Messages that do
// not decode as T are logged and skipped.
func (t TypedTopic[T]) Subscribe(ctx context.Context, fn func(T)) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	return Subscribe(ctx, t.broker, t.topic, func(_ context.Context, m *Message[T]) error {
		fn(m.Data)
		return nil
	})
}

// Watch calls fn with each message on the bound topic, with its envelope.
func (t TypedTopic[T]) Watch(ctx context.Context, fn MessageHandler[T], opts ...SubscribeOption) (func(), error) {
	return Subscribe(ctx, t.broker, t.topic, fn, opts...)
}

// Topic returns the bound topic.
func (t TypedTopic[T]) Topic() Topic[T] { return t.topic }
