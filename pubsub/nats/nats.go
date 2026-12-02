// Package nats is a pubsub.Broker over NATS JetStream. Topics map to subjects
// under a prefix inside one stream; every subscriber gets its own ordered
// ephemeral consumer that starts at the next published message.
package nats

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	natsgo "github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// Option configures a Broker.
type Option func(*Broker)

// WithStream sets the JetStream stream name. Default "FLETCH_PUBSUB".
func WithStream(name string) Option { return func(b *Broker) { b.stream = name } }

// WithSubjectPrefix sets the subject prefix owned by the stream. Default
// "fletch.pubsub".
func WithSubjectPrefix(prefix string) Option { return func(b *Broker) { b.prefix = prefix } }

// WithMaxAge sets how long the stream keeps messages. Default 1h.
func WithMaxAge(d time.Duration) Option { return func(b *Broker) { b.maxAge = d } }

// WithMemoryStorage keeps the stream in memory instead of on disk.
func WithMemoryStorage() Option { return func(b *Broker) { b.storage = jetstream.MemoryStorage } }

// WithNATSOptions passes options (credentials, TLS, nkeys, ...) to the
// connection. Their values are never reported by Describe.
func WithNATSOptions(opts ...natsgo.Option) Option {
	return func(b *Broker) { b.natsOpts = append(b.natsOpts, opts...) }
}

// Broker implements pubsub.Broker over NATS JetStream.
type Broker struct {
	url      string
	stream   string
	prefix   string
	maxAge   time.Duration
	storage  jetstream.StorageType
	natsOpts []natsgo.Option

	startMu sync.Mutex
	started bool
	closed  bool
	conn    *natsgo.Conn
	js      jetstream.JetStream
	jstream jetstream.Stream

	mu   sync.Mutex
	subs map[*subscriber]struct{}
}

var _ pubsub.Broker = (*Broker)(nil)

// New returns a Broker for the given server URL (comma-separated for several
// servers). It does no I/O; call Start, or let the first Publish/Subscribe
// start it.
func New(serverURL string, opts ...Option) *Broker {
	b := &Broker{
		url:     serverURL,
		stream:  "FLETCH_PUBSUB",
		prefix:  "fletch.pubsub",
		maxAge:  time.Hour,
		storage: jetstream.FileStorage,
		subs:    map[*subscriber]struct{}{},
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

// Close ends all subscriptions and closes the connection.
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

// subject maps any topic string to one subject token under the prefix:
// '%', '.', '*', '>', whitespace and control or non-ASCII bytes are
// percent-escaped, and the empty topic is a lone '%'.
func (b *Broker) subject(topic string) string {
	if topic == "" {
		return b.prefix + ".%"
	}
	var sb strings.Builder
	sb.WriteString(b.prefix)
	sb.WriteByte('.')
	for i := 0; i < len(topic); i++ {
		c := topic[i]
		if c <= ' ' || c >= 0x7f || strings.IndexByte("%.*>", c) >= 0 {
			fmt.Fprintf(&sb, "%%%02X", c)
			continue
		}
		sb.WriteByte(c)
	}
	return sb.String()
}

// Publish stores payload in the stream and waits for the server's ack.
func (b *Broker) Publish(ctx context.Context, topic string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.ensureStarted(ctx); err != nil {
		return err
	}
	if _, err := b.js.Publish(ctx, b.subject(topic), payload); err != nil {
		return fmt.Errorf("nats: publish: %w", err)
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
	cons, err := b.jstream.OrderedConsumer(ctx, jetstream.OrderedConsumerConfig{
		FilterSubjects: []string{b.subject(topic)},
		DeliverPolicy:  jetstream.DeliverNewPolicy,
	})
	if err != nil {
		return nil, fmt.Errorf("nats: consumer: %w", err)
	}
	cc, err := cons.Consume(func(m jetstream.Msg) { s.push(append([]byte(nil), m.Data()...)) })
	if err != nil {
		return nil, fmt.Errorf("nats: consume: %w", err)
	}
	s.halt = cc.Stop
	b.mu.Lock()
	b.subs[s] = struct{}{}
	b.mu.Unlock()
	go s.run()

	var once sync.Once
	var stop func() bool
	cancel := func() {
		once.Do(func() {
			if stop != nil {
				stop()
			}
			b.mu.Lock()
			delete(b.subs, s)
			b.mu.Unlock()
			s.stop()
		})
	}
	stop = context.AfterFunc(ctx, cancel)
	return cancel, nil
}

type subscriber struct {
	fn     func([]byte)
	halt   func()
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

func (s *subscriber) stop() {
	s.mu.Lock()
	already := s.closed
	s.closed = true
	s.queue = nil
	s.cond.Broadcast()
	s.mu.Unlock()
	if !already && s.halt != nil {
		s.halt()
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
		p := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		s.mu.Unlock()
		s.fn(p)
	}
}
