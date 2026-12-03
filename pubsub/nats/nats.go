// Package nats is a pubsub.Broker over NATS JetStream. Topics map to subjects
// under a prefix inside one stream, with each '.'-separated topic segment
// one subject token, so patterns use NATS's own '*' and '>' wildcards.
//
// A broadcast subscriber gets its own ordered ephemeral consumer that starts
// at the next published message. A consumer group (pubsub.GroupDriver) is a
// durable consumer with explicit acks shared by its members, so each
// message is delivered at least once per group, to one member at a time,
// and a handler error naks it for redelivery after a backoff. The envelope (ID, metadata, trace, publish
// time) travels in message headers.
package nats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Header names carrying the message envelope.
const (
	HeaderID          = "Fletch-Id"
	HeaderTopic       = "Fletch-Topic"
	HeaderMeta        = "Fletch-Meta"
	HeaderTrace       = "Fletch-Trace"
	HeaderPublishedAt = "Fletch-Published-At"
)

// Option configures a Broker.
type Option func(*Broker)

// WithStream sets the JetStream stream name. Default "FLETCH_PUBSUB".
func WithStream(name string) Option { return func(b *Broker) { b.stream = name } }

// WithSubjectPrefix sets the subject prefix owned by the stream. Default
// "fletch.pubsub".
func WithSubjectPrefix(prefix string) Option { return func(b *Broker) { b.prefix = prefix } }

// WithMaxAge sets how long the stream keeps messages, including ones a
// consumer group has not handled yet. Default 1h.
func WithMaxAge(d time.Duration) Option { return func(b *Broker) { b.maxAge = d } }

// WithMemoryStorage keeps the stream in memory instead of on disk.
func WithMemoryStorage() Option { return func(b *Broker) { b.storage = jetstream.MemoryStorage } }

// WithNATSOptions passes options (credentials, TLS, nkeys, ...) to the
// connection. Their values are never reported by Describe.
func WithNATSOptions(opts ...natsgo.Option) Option {
	return func(b *Broker) { b.natsOpts = append(b.natsOpts, opts...) }
}

// WithMaxAttempts sets how many times a consumer group delivery is tried
// before it is terminated. Default 10.
func WithMaxAttempts(n int) Option {
	return func(b *Broker) {
		if n > 0 {
			b.maxAttempts = n
		}
	}
}

// WithRetryDelay sets the wait before the first redelivery of a failed
// group delivery; each later one waits twice as long, up to a minute.
// Default 1s.
func WithRetryDelay(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.retryDelay = d
		}
	}
}

// WithAckWait sets how long a group delivery may run before JetStream
// redelivers it. Default 30s.
func WithAckWait(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.ackWait = d
		}
	}
}

// Broker implements pubsub.Broker over NATS JetStream.
type Broker struct {
	url         string
	stream      string
	prefix      string
	maxAge      time.Duration
	storage     jetstream.StorageType
	natsOpts    []natsgo.Option
	maxAttempts int
	retryDelay  time.Duration
	ackWait     time.Duration

	startMu sync.Mutex
	started bool
	closed  bool
	conn    *natsgo.Conn
	js      jetstream.JetStream
	jstream jetstream.Stream

	mu   sync.Mutex
	subs map[*subscriber]struct{}
}

var (
	_ pubsub.Broker        = (*Broker)(nil)
	_ pubsub.GroupDriver   = (*Broker)(nil)
	_ pubsub.PatternDriver = (*Broker)(nil)
)

// New returns a Broker for the given server URL (comma-separated for several
// servers). It does no I/O; call Start, or let the first Publish/Subscribe
// start it.
func New(serverURL string, opts ...Option) *Broker {
	b := &Broker{
		url:         serverURL,
		stream:      "FLETCH_PUBSUB",
		prefix:      "fletch.pubsub",
		maxAge:      time.Hour,
		storage:     jetstream.FileStorage,
		maxAttempts: 10,
		retryDelay:  time.Second,
		ackWait:     30 * time.Second,
		subs:        map[*subscriber]struct{}{},
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Describe reports the provider with credentials removed.
func (b *Broker) Describe() pubsub.Description {
	s := map[string]string{
		"url":            redactURL(b.url),
		"stream":         b.stream,
		"subject_prefix": b.prefix,
	}
	if len(b.natsOpts) > 0 || strings.Contains(b.url, "@") {
		s["auth"] = pubsub.Redacted
	}
	return pubsub.Description{Provider: "pubsub.nats", Settings: s}
}

func redactURL(raw string) string {
	parts := strings.Split(raw, ",")
	for i, p := range parts {
		p = strings.TrimSpace(p)
		u, err := url.Parse(p)
		if err != nil || u.Host == "" {
			if at := strings.LastIndex(p, "@"); at >= 0 {
				p = pubsub.Redacted + "@" + p[at+1:]
			}
			parts[i] = p
			continue
		}
		if u.User != nil {
			parts[i] = u.Scheme + "://" + pubsub.Redacted + "@" + u.Host + u.RequestURI()
			continue
		}
		parts[i] = p
	}
	return strings.Join(parts, ",")
}

// Start connects and ensures the stream exists. ctx bounds setup only. Start
// is idempotent.
func (b *Broker) Start(ctx context.Context) error {
	b.startMu.Lock()
	defer b.startMu.Unlock()
	if b.closed {
		return errors.New("nats: closed")
	}
	if b.started {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if b.stream == "" || b.prefix == "" {
		return errors.New("nats: stream and subject prefix are required")
	}
	conn, err := natsgo.Connect(b.url, append([]natsgo.Option{natsgo.Name("fletch-pubsub")}, b.natsOpts...)...)
	if err != nil {
		return fmt.Errorf("nats: connect: %w", errors.New(redactErr(err, b.url)))
	}
	js, err := jetstream.New(conn)
	if err != nil {
		conn.Close()
		return fmt.Errorf("nats: jetstream: %w", err)
	}
	st, err := js.CreateOrUpdateStream(ctx, jetstream.StreamConfig{
		Name:      b.stream,
		Subjects:  []string{b.prefix + ".>"},
		Retention: jetstream.LimitsPolicy,
		Storage:   b.storage,
		MaxAge:    b.maxAge,
	})
	if err != nil {
		conn.Close()
		return fmt.Errorf("nats: stream %q: %w", b.stream, err)
	}
	b.conn, b.js, b.jstream, b.started = conn, js, st, true
	return nil
}

func redactErr(err error, raw string) string {
	msg := err.Error()
	for _, p := range strings.Split(raw, ",") {
		if u, e := url.Parse(strings.TrimSpace(p)); e == nil && u.User != nil {
			if pw, ok := u.User.Password(); ok && pw != "" {
				msg = strings.ReplaceAll(msg, pw, pubsub.Redacted)
			}
			msg = strings.ReplaceAll(msg, u.User.Username(), pubsub.Redacted)
		}
	}
	return msg
}

// Close ends all subscriptions and closes the connection. Consumer groups'
// durable consumers stay on the server.
func (b *Broker) Close() error {
	b.startMu.Lock()
	if b.closed {
		b.startMu.Unlock()
		return nil
	}
	b.closed = true
	conn := b.conn
	b.startMu.Unlock()

	b.mu.Lock()
	subs := make([]*subscriber, 0, len(b.subs))
	for s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.Unlock()
	for _, s := range subs {
		s.stop()
	}
	if conn != nil {
		conn.Close()
	}
	return nil
}

func (b *Broker) ensureStarted(ctx context.Context) error {
	b.startMu.Lock()
	ok, closed := b.started, b.closed
	b.startMu.Unlock()
	if closed {
		return errors.New("nats: closed")
	}
	if ok {
		return nil
	}
	return b.Start(ctx)
}

// escapeToken maps one topic segment to a subject token: '%', '*', '>',
// whitespace and control or non-ASCII bytes are percent-escaped, and the
// empty segment is a lone '%'.
func escapeToken(seg string) string {
	if seg == "" {
		return "%"
	}
	var sb strings.Builder
	for i := 0; i < len(seg); i++ {
		c := seg[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte("%*>", c) >= 0 {
			fmt.Fprintf(&sb, "%%%02X", c)
			continue
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

// subject maps a topic to a subject under the prefix, one token per
// '.'-separated segment.
func (b *Broker) subject(topic string) string {
	segs := strings.Split(topic, ".")
	for i, s := range segs {
		segs[i] = escapeToken(s)
	}
	return b.prefix + "." + strings.Join(segs, ".")
}

// patternSubject maps a pubsub pattern to a subject filter; '*' and '>'
// segments stay NATS wildcards.
func (b *Broker) patternSubject(pattern string) string {
	segs := strings.Split(pattern, ".")
	for i, s := range segs {
		if s != "*" && s != ">" {
			segs[i] = escapeToken(s)
		}
	}
	return b.prefix + "." + strings.Join(segs, ".")
}

// Publish stores msg in the stream and waits for the server's ack.
func (b *Broker) Publish(ctx context.Context, msg *pubsub.RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return err
	}
	nm := natsgo.NewMsg(b.subject(msg.Topic))
	nm.Data = msg.Payload
	nm.Header.Set(HeaderID, msg.ID)
	nm.Header.Set(HeaderTopic, msg.Topic)
	nm.Header.Set(HeaderPublishedAt, msg.PublishedAt.UTC().Format(time.RFC3339Nano))
	if msg.Trace != "" {
		nm.Header.Set(HeaderTrace, msg.Trace)
	}
	if len(msg.Meta) > 0 {
		raw, err := json.Marshal(msg.Meta)
		if err != nil {
			return fmt.Errorf("nats: publish: %w", err)
		}
		nm.Header.Set(HeaderMeta, string(raw))
	}
	if msg.DedupID != "" {
		nm.Header.Set(natsgo.MsgIdHdr, msg.DedupID)
	}
	if _, err := b.js.PublishMsg(ctx, nm); err != nil {
		return fmt.Errorf("nats: publish: %w", err)
	}
	return nil
}

func (b *Broker) decode(m jetstream.Msg) *pubsub.RawMessage {
	h := m.Headers()
	msg := &pubsub.RawMessage{
		ID:      h.Get(HeaderID),
		Topic:   h.Get(HeaderTopic),
		Payload: append([]byte(nil), m.Data()...),
		Trace:   h.Get(HeaderTrace),
	}
	if raw := h.Get(HeaderMeta); raw != "" {
		_ = json.Unmarshal([]byte(raw), &msg.Meta)
	}
	if at, err := time.Parse(time.RFC3339Nano, h.Get(HeaderPublishedAt)); err == nil {
		msg.PublishedAt = at
	}
	return msg
}

// Subscribe delivers messages published on topic after it returns.
func (b *Broker) Subscribe(ctx context.Context, topic string, fn pubsub.Handler) (func(), error) {
	return b.subscribeOrdered(ctx, b.subject(topic), fn)
}

// SubscribePattern delivers messages published after it returns on every
// topic pattern matches.
func (b *Broker) SubscribePattern(ctx context.Context, pattern string, fn pubsub.Handler) (func(), error) {
	if err := pubsub.ValidatePattern(pattern); err != nil {
		return nil, err
	}
	return b.subscribeOrdered(ctx, b.patternSubject(pattern), fn)
}

func (b *Broker) subscribeOrdered(ctx context.Context, filter string, fn pubsub.Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return nil, err
	}
	cons, err := b.jstream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{filter},
		DeliverPolicy:  jetstream.DeliverNewPolicy,
	})
	if err != nil {
		return nil, fmt.Errorf("nats: consumer: %w", err)
	}
	s := newSubscriber(ctx, func(ctx context.Context, d delivery) { _ = fn(ctx, d.msg) }, nil)
	return b.consume(ctx, cons, s, "")
}

// durableName is the consumer name of group on topic: the group with
// unsafe characters replaced, plus a hash of both, so names stay unique.
func durableName(group, topic string) string {
	h := fnv.New64a()
	h.Write([]byte(group + "\x00" + topic))
	safe := strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '_'
	}, group)
	if len(safe) > 32 {
		safe = safe[:32]
	}
	return fmt.Sprintf("%s_%016x", safe, h.Sum64())
}

func (b *Broker) backoff(attempt int) time.Duration {
	d := b.retryDelay
	for i := 1; i < attempt && d < time.Minute; i++ {
		d *= 2
	}
	return min(d, time.Minute)
}

// SubscribeGroup joins consumer group group on topic. The group is a
// durable consumer that starts with the first subscription; later members
// share it.
func (b *Broker) SubscribeGroup(ctx context.Context, topic, group string, fn pubsub.Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if group == "" {
		return nil, errors.New("nats: empty group name")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return nil, err
	}
	cons, err := b.jstream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Durable:       durableName(group, topic),
		FilterSubject: b.subject(topic),
		AckPolicy:     jetstream.AckExplicitPolicy,
		DeliverPolicy: jetstream.DeliverNewPolicy,
		AckWait:       b.ackWait,
		MaxDeliver:    b.maxAttempts,
	})
	if err != nil {
		return nil, fmt.Errorf("nats: consumer group %q: %w", group, err)
	}
	s := newSubscriber(ctx, func(ctx context.Context, d delivery) {
		d.msg.Group = group
		herr := fn(ctx, d.msg)
		if herr == nil {
			_ = d.jm.Ack()
			return
		}
		attempt := 1
		if md, err := d.jm.Metadata(); err == nil {
			attempt = int(md.NumDelivered)
		}
		if attempt >= b.maxAttempts {
			slog.Default().Error("pubsub/nats: group delivery failed for good",
				"topic", d.msg.Topic, "group", group, "id", d.msg.ID, "attempts", attempt, "error", herr)
			_ = d.jm.TermWithReason(herr.Error())
			return
		}
		_ = d.jm.NakWithDelay(b.backoff(attempt))
	}, func(d delivery) { _ = d.jm.Nak() })
	return b.consume(ctx, cons, s, group)
}

// DeleteGroup removes consumer group group on topic from the server.
func (b *Broker) DeleteGroup(ctx context.Context, topic, group string) error {
	if err := b.ensureStarted(ctx); err != nil {
		return err
	}
	return b.jstream.DeleteConsumer(ctx, durableName(group, topic))
}

func (b *Broker) consume(ctx context.Context, cons jetstream.Consumer, s *subscriber, group string) (func(), error) {
	cc, err := cons.Consume(func(m jetstream.Msg) {
		msg := b.decode(m)
		if msg.Topic == "" {
			msg.Topic = b.topicOf(m.Subject())
		}
		s.push(delivery{msg: msg, jm: m})
	})
	if err != nil {
		return nil, fmt.Errorf("nats: consume: %w", err)
	}
	s.halt = cc.Stop
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	go s.run()

	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			b.mu.Lock()
			delete(b.subs, s)
			b.mu.Unlock()
			s.stop()
		})
	}
	stop := context.AfterFunc(ctx, cleanup)
	return func() {
		stop()
		cleanup()
	}, nil
}

// topicOf reverses subject for messages published without the topic
// header.
func (b *Broker) topicOf(subject string) string {
	segs := strings.Split(strings.TrimPrefix(subject, b.prefix+"."), ".")
	for i, s := range segs {
		if s == "%" {
			segs[i] = ""
			continue
		}
		if u, err := url.PathUnescape(s); err == nil {
			segs[i] = u
		}
	}
	return strings.Join(segs, ".")
}

type delivery struct {
	msg *pubsub.RawMessage
	jm  jetstream.Msg
}

type subscriber struct {
	ctx      context.Context
	handle   func(context.Context, delivery)
	leftover func(delivery)
	halt     func()
	mu       sync.Mutex
	cond     *sync.Cond
	queue    []delivery
	closed   bool
}

func newSubscriber(ctx context.Context, handle func(context.Context, delivery), leftover func(delivery)) *subscriber {
	s := &subscriber{ctx: ctx, handle: handle, leftover: leftover}
	s.cond = sync.NewCond(&s.mu)
	return s
}

func (s *subscriber) push(d delivery) {
	s.mu.Lock()
	closed := s.closed
	if !closed {
		s.queue = append(s.queue, d)
		s.cond.Signal()
	}
	s.mu.Unlock()
	if closed && s.leftover != nil {
		s.leftover(d)
	}
}

func (s *subscriber) stop() {
	s.mu.Lock()
	already := s.closed
	s.closed = true
	left := s.queue
	s.queue = nil
	s.cond.Broadcast()
	s.mu.Unlock()
	if already {
		return
	}
	if s.halt != nil {
		s.halt()
	}
	if s.leftover != nil {
		for _, d := range left {
			s.leftover(d)
		}
	}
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
		d := s.queue[0]
		s.queue[0] = delivery{}
		s.queue = s.queue[1:]
		s.mu.Unlock()
		s.handle(s.ctx, d)
	}
}
