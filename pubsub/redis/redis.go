// Package redis is a pubsub.Broker over Redis.
//
// A broadcast subscription (Subscribe, SubscribePattern) is a Redis Pub/Sub
// subscription, so every subscriber on every replica sees each message that
// is published after its subscription is confirmed. Patterns use PSUBSCRIBE
// with Fletch's own '.'-segment matching applied to each message, so '*' is
// exactly one segment and a trailing '>' is one or more.
//
// A consumer group (SubscribeGroup) is a Redis Streams consumer group.
// Publish also appends each message to a capped stream for its topic, and
// the members of a group share that stream with XREADGROUP, so each message
// is handled by one member of each group. A message is acknowledged when
// the handler returns nil. After an error the member that failed retries it
// with exponential backoff, and a message whose member stopped, or crashed,
// without acknowledging it is claimed by another member once it has been
// idle for the ack wait. A message that fails MaxAttempts times is dropped.
//
// The whole envelope (ID, topic, payload, metadata, publish time, trace)
// travels as JSON.
package redis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/pubsub"
	goredis "github.com/redis/go-redis/v9"
)

const streamField = "d"

// Option configures a Broker.
type Option func(*Broker)

// WithPrefix sets the prefix of every key and channel the broker uses.
// Default "fletch:pubsub:".
func WithPrefix(prefix string) Option { return func(b *Broker) { b.prefix = prefix } }

// WithMaxLen caps each topic's stream at about n entries, which bounds how
// far a consumer group can fall behind. Default 10000.
func WithMaxLen(n int64) Option { return func(b *Broker) { b.maxLen = n } }

// WithRetryDelay sets the wait before the first retry of a failed group
// delivery; each later one waits twice as long, up to a minute. Default 1s.
func WithRetryDelay(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.retryDelay = d
		}
	}
}

// WithMaxAttempts sets how many times a group delivery is tried before it
// is dropped. Default 10.
func WithMaxAttempts(n int) Option {
	return func(b *Broker) {
		if n > 0 {
			b.maxAttempts = n
		}
	}
}

// WithAckWait sets how long a group delivery may stay unacknowledged before
// another member of the group claims it. Default 30s.
func WithAckWait(d time.Duration) Option {
	return func(b *Broker) {
		if d > 0 {
			b.ackWait = d
		}
	}
}

// WithClient uses an existing client, such as a cluster or sentinel
// client. The broker does not close it.
func WithClient(c goredis.UniversalClient) Option {
	return func(b *Broker) { b.client, b.ownClient = c, false }
}

// WithRedisOptions adjusts the connection options parsed from the URL.
func WithRedisOptions(fn func(*goredis.Options)) Option {
	return func(b *Broker) { b.tweak = append(b.tweak, fn) }
}

// Broker implements pubsub.Broker, pubsub.GroupDriver, and
// pubsub.PatternDriver over Redis.
type Broker struct {
	client      goredis.UniversalClient
	ownClient   bool
	initErr     error
	desc        map[string]string
	tweak       []func(*goredis.Options)
	prefix      string
	maxLen      int64
	retryDelay  time.Duration
	maxAttempts int
	ackWait     time.Duration
	block       time.Duration

	mu     sync.Mutex
	closed bool
	subs   map[*subscription]struct{}
	wg     sync.WaitGroup
}

var (
	_ pubsub.Broker        = (*Broker)(nil)
	_ pubsub.GroupDriver   = (*Broker)(nil)
	_ pubsub.PatternDriver = (*Broker)(nil)
)

type subscription struct{ stop context.CancelFunc }

// New returns a Broker for a redis:// or rediss:// URL. It does no I/O.
func New(redisURL string, opts ...Option) *Broker {
	b := &Broker{
		prefix:      "fletch:pubsub:",
		maxLen:      10000,
		retryDelay:  time.Second,
		maxAttempts: 10,
		ackWait:     30 * time.Second,
		block:       200 * time.Millisecond,
		subs:        map[*subscription]struct{}{},
		desc:        map[string]string{},
	}
	b.client, b.ownClient = nil, true
	for _, o := range opts {
		o(b)
	}
	if b.client != nil {
		b.desc["client"] = "external"
		return b
	}
	ro, err := goredis.ParseURL(redisURL)
	if err != nil {
		b.initErr = errors.New("redis: invalid URL")
		return b
	}
	for _, fn := range b.tweak {
		fn(ro)
	}
	b.desc["addr"] = ro.Addr
	b.desc["db"] = fmt.Sprint(ro.DB)
	if ro.TLSConfig != nil {
		b.desc["tls"] = "true"
	}
	if ro.Username != "" || ro.Password != "" {
		b.desc["auth"] = pubsub.Redacted
	}
	b.client = goredis.NewClient(ro)
	return b
}

// Describe reports the provider with credentials removed.
func (b *Broker) Describe() pubsub.Description {
	s := make(map[string]string, len(b.desc)+2)
	for k, v := range b.desc {
		s[k] = v
	}
	s["key_prefix"] = b.prefix
	s["stream_maxlen"] = fmt.Sprint(b.maxLen)
	return pubsub.Description{
		Provider:     "pubsub.redis",
		Settings:     s,
		Capabilities: []string{pubsub.CapGroups, pubsub.CapPatterns},
	}
}

// Close ends every subscription and closes the connection pool if the
// broker made it. It is safe to call more than once.
func (b *Broker) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	subs := make([]*subscription, 0, len(b.subs))
	for s := range b.subs {
		subs = append(subs, s)
	}
	b.mu.Unlock()
	for _, s := range subs {
		s.stop()
	}
	b.wg.Wait()
	if b.ownClient && b.client != nil {
		return b.client.Close()
	}
	return nil
}

func (b *Broker) usable(ctx context.Context) error {
	if b.initErr != nil {
		return b.initErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return errors.New("redis: closed")
	}
	return nil
}

func (b *Broker) channel(topic string) string { return b.prefix + "t:" + topic }
func (b *Broker) stream(topic string) string  { return b.prefix + "s:" + topic }

// Publish sends msg to the topic's Pub/Sub channel and appends it to the
// topic's stream.
func (b *Broker) Publish(ctx context.Context, msg *pubsub.RawMessage) error {
	if err := b.usable(ctx); err != nil {
		return err
	}
	c := msg.Clone()
	c.Group = ""
	data, err := json.Marshal(c)
	if err != nil {
		return fmt.Errorf("redis: encode: %w", err)
	}
	pipe := b.client.Pipeline()
	add := &goredis.XAddArgs{Stream: b.stream(msg.Topic), Values: map[string]any{streamField: data}}
	if b.maxLen > 0 {
		add.MaxLen, add.Approx = b.maxLen, true
	}
	pipe.XAdd(ctx, add)
	pipe.Publish(ctx, b.channel(msg.Topic), data)
	if _, err := pipe.Exec(ctx); err != nil {
		return fmt.Errorf("redis: publish %q: %w", msg.Topic, err)
	}
	return nil
}

// Subscribe is a Redis Pub/Sub subscription to topic.
func (b *Broker) Subscribe(ctx context.Context, topic string, fn pubsub.Handler) (func(), error) {
	ch := b.channel(topic)
	return b.listen(ctx, func(c context.Context) *goredis.PubSub { return b.client.Subscribe(c, ch) }, nil, fn)
}

// SubscribePattern is a Redis PSUBSCRIBE for pattern.
func (b *Broker) SubscribePattern(ctx context.Context, pattern string, fn pubsub.Handler) (func(), error) {
	if err := pubsub.ValidatePattern(pattern); err != nil {
		return nil, err
	}
	glob := b.prefix
	glob = escapeGlob(glob) + "t:" + globPattern(pattern)
	match := func(topic string) bool { return pubsub.MatchPattern(pattern, topic) }
	return b.listen(ctx, func(c context.Context) *goredis.PubSub { return b.client.PSubscribe(c, glob) }, match, fn)
}

func (b *Broker) listen(ctx context.Context, open func(context.Context) *goredis.PubSub, match func(string) bool, fn pubsub.Handler) (func(), error) {
	if err := b.usable(ctx); err != nil {
		return nil, err
	}
	sctx, stop := context.WithCancel(ctx)
	ps := open(sctx)
	rctx, rcancel := context.WithTimeout(sctx, 10*time.Second)
	_, err := ps.Receive(rctx)
	rcancel()
	if err != nil {
		_ = ps.Close()
		stop()
		return nil, fmt.Errorf("redis: subscribe: %w", err)
	}
	sub := &subscription{stop: stop}
	if !b.register(sub) {
		_ = ps.Close()
		stop()
		return nil, errors.New("redis: closed")
	}
	msgs := ps.Channel(goredis.WithChannelSize(1024))
	go func() {
		defer b.wg.Done()
		defer b.unregister(sub)
		defer func() { _ = ps.Close() }()
		for {
			select {
			case <-sctx.Done():
				return
			case m, ok := <-msgs:
				if !ok {
					return
				}
				raw, err := decode([]byte(m.Payload))
				if err != nil {
					slog.Warn("pubsub.redis: undecodable message", "channel", m.Channel, "error", err)
					continue
				}
				if match != nil && !match(raw.Topic) {
					continue
				}
				if sctx.Err() != nil {
					return
				}
				if err := fn(sctx, raw); err != nil {
					slog.Warn("pubsub.redis: handler error", "topic", raw.Topic, "id", raw.ID, "error", err)
				}
			}
		}
	}()
	return stop, nil
}

func (b *Broker) register(s *subscription) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	b.subs[s] = struct{}{}
	b.wg.Add(1)
	return true
}

func (b *Broker) unregister(s *subscription) {
	b.mu.Lock()
	delete(b.subs, s)
	b.mu.Unlock()
}

func decode(data []byte) (*pubsub.RawMessage, error) {
	var m pubsub.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	m.Group = ""
	return &m, nil
}

func escapeGlob(s string) string {
	if !strings.ContainsAny(s, `\*?[]`) {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if strings.IndexByte(`\*?[]`, s[i]) >= 0 {
			sb.WriteByte('\\')
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

// globPattern turns a Fletch pattern into a Redis glob that matches a
// superset of it: wildcards become '*', and the rest is escaped.
func globPattern(pattern string) string {
	segs := strings.Split(pattern, ".")
	for i, s := range segs {
		if s == "*" || s == ">" {
			segs[i] = "*"
			continue
		}
		segs[i] = escapeGlob(s)
	}
	return strings.Join(segs, ".")
}

func backoff(base time.Duration, attempt int) time.Duration {
	d := base
	for i := 1; i < attempt && d < time.Minute; i++ {
		d *= 2
	}
	return min(d, time.Minute)
}
