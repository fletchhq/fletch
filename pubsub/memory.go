package pubsub

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

type delivery struct {
	msg     *RawMessage
	attempt int
}

// inbox is one subscriber's unbounded queue, drained in order by its own
// goroutine, so a slow subscriber cannot hold up the others.
type inbox struct {
	fn     func(delivery)
	mu     sync.Mutex
	cond   *sync.Cond
	queue  []delivery
	closed bool
}

func newInbox(fn func(delivery)) *inbox {
	s := &inbox{fn: fn}
	s.cond = sync.NewCond(&s.mu)
	go s.run()
	return s
}

func (s *inbox) push(d delivery) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.queue = append(s.queue, d)
	s.cond.Signal()
	return true
}

// close stops the inbox and returns what it had not started.
func (s *inbox) close() []delivery {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	left := s.queue
	s.queue = nil
	s.cond.Broadcast()
	return left
}

func (s *inbox) run() {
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
		s.fn(d)
	}
}

// MemoryOption configures Memory.
type MemoryOption func(*memoryBroker)

// WithGroupRetry sets how many times a consumer group delivery is tried
// and the wait before each retry. Default 5 attempts, 100ms apart. A
// message whose last attempt fails is logged and dropped.
func WithGroupRetry(maxAttempts int, delay time.Duration) MemoryOption {
	return func(b *memoryBroker) {
		if maxAttempts > 0 {
			b.maxAttempts = maxAttempts
		}
		if delay >= 0 {
			b.retryDelay = delay
		}
	}
}

type memPattern struct {
	pattern string
	box     *inbox
}

type memGroup struct {
	name, topic string
	members     []*inbox
	next        int
	backlog     []delivery
}

// dispatch hands d to the next member, round robin, or keeps it until a
// member joins. Callers hold the broker's lock.
func (g *memGroup) dispatch(d delivery) {
	for len(g.members) > 0 {
		i := g.next % len(g.members)
		if g.members[i].push(d) {
			g.next++
			return
		}
		g.members = append(g.members[:i], g.members[i+1:]...)
	}
	g.backlog = append(g.backlog, d)
}

type memoryBroker struct {
	maxAttempts int
	retryDelay  time.Duration

	mu       sync.Mutex
	topics   map[string]map[*inbox]struct{}
	patterns map[*memPattern]struct{}
	groups   map[string]map[string]*memGroup
}

var (
	_ GroupDriver   = (*memoryBroker)(nil)
	_ PatternDriver = (*memoryBroker)(nil)
)

// Memory returns an in-process broker with consumer groups and patterns.
// Publish never blocks. Consumer groups live as long as the broker: a
// group with no members keeps its messages until one joins.
func Memory(opts ...MemoryOption) Broker {
	b := &memoryBroker{
		maxAttempts: 5,
		retryDelay:  100 * time.Millisecond,
		topics:      map[string]map[*inbox]struct{}{},
		patterns:    map[*memPattern]struct{}{},
		groups:      map[string]map[string]*memGroup{},
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

func (b *memoryBroker) Publish(ctx context.Context, msg *RawMessage) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.topics[msg.Topic] {
		s.push(delivery{msg: msg.Clone(), attempt: 1})
	}
	for p := range b.patterns {
		if MatchPattern(p.pattern, msg.Topic) {
			p.box.push(delivery{msg: msg.Clone(), attempt: 1})
		}
	}
	for _, g := range b.groups[msg.Topic] {
		c := msg.Clone()
		c.Group = g.name
		g.dispatch(delivery{msg: c, attempt: 1})
	}
	return nil
}

func broadcastInbox(ctx context.Context, fn Handler) *inbox {
	return newInbox(func(d delivery) { _ = fn(ctx, d.msg) })
}

func (b *memoryBroker) Subscribe(ctx context.Context, topic string, fn Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := broadcastInbox(ctx, fn)
	b.mu.Lock()
	if b.topics[topic] == nil {
		b.topics[topic] = map[*inbox]struct{}{}
	}
	b.topics[topic][s] = struct{}{}
	b.mu.Unlock()
	return cancelOnce(ctx, func() {
		b.mu.Lock()
		delete(b.topics[topic], s)
		if len(b.topics[topic]) == 0 {
			delete(b.topics, topic)
		}
		b.mu.Unlock()
		s.close()
	}), nil
}

func (b *memoryBroker) SubscribePattern(ctx context.Context, pattern string, fn Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if err := ValidatePattern(pattern); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p := &memPattern{pattern: pattern, box: broadcastInbox(ctx, fn)}
	b.mu.Lock()
	b.patterns[p] = struct{}{}
	b.mu.Unlock()
	return cancelOnce(ctx, func() {
		b.mu.Lock()
		delete(b.patterns, p)
		b.mu.Unlock()
		p.box.close()
	}), nil
}

func (b *memoryBroker) SubscribeGroup(ctx context.Context, topic, group string, fn Handler) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil handler")
	}
	if group == "" {
		return nil, errors.New("pubsub: empty group name")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.groups[topic] == nil {
		b.groups[topic] = map[string]*memGroup{}
	}
	g := b.groups[topic][group]
	if g == nil {
		g = &memGroup{name: group, topic: topic}
		b.groups[topic][group] = g
	}
	m := newInbox(func(d delivery) {
		if err := fn(ctx, d.msg); err != nil {
			b.retry(g, d, err)
		}
	})
	g.members = append(g.members, m)
	backlog := g.backlog
	g.backlog = nil
	for _, d := range backlog {
		g.dispatch(d)
	}
	return cancelOnce(ctx, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		for i, x := range g.members {
			if x == m {
				g.members = append(g.members[:i], g.members[i+1:]...)
				break
			}
		}
		left := m.close()
		for _, d := range left {
			g.dispatch(d)
		}
	}), nil
}

func (b *memoryBroker) retry(g *memGroup, d delivery, err error) {
	if d.attempt >= b.maxAttempts {
		slog.Default().Error("pubsub: group delivery failed for good; message dropped",
			"topic", d.msg.Topic, "id", d.msg.ID, "group", g.name, "attempts", d.attempt, "error", err)
		return
	}
	next := delivery{msg: d.msg, attempt: d.attempt + 1}
	time.AfterFunc(b.retryDelay, func() {
		b.mu.Lock()
		g.dispatch(next)
		b.mu.Unlock()
	})
}

func (b *memoryBroker) Describe() Description {
	return Description{Provider: "pubsub.memory"}
}

// cancelOnce returns a cancel func that runs cleanup once, on the first
// call or when ctx is done.
func cancelOnce(ctx context.Context, cleanup func()) func() {
	var once sync.Once
	run := func() { once.Do(cleanup) }
	stop := context.AfterFunc(ctx, run)
	return func() {
		stop()
		run()
	}
}
