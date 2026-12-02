package pubsub

import (
	"context"
	"errors"
	"sync"
)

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

type memoryBroker struct {
	mu     sync.RWMutex
	topics map[string]map[*subscriber]struct{}
}

// Memory returns an in-process broker. Each subscriber has its own unbounded
// queue and goroutine, so Publish never blocks and a slow subscriber cannot
// hold up the others.
func Memory() Broker {
	return &memoryBroker{topics: map[string]map[*subscriber]struct{}{}}
}

func (b *memoryBroker) Publish(ctx context.Context, topic string, payload []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.RLock()
	subs := make([]*subscriber, 0, len(b.topics[topic]))
	for s := range b.topics[topic] {
		subs = append(subs, s)
	}
	b.mu.RUnlock()
	for _, s := range subs {
		s.push(append([]byte(nil), payload...))
	}
	return nil
}

func (b *memoryBroker) Subscribe(ctx context.Context, topic string, fn func([]byte)) (func(), error) {
	if fn == nil {
		return nil, errors.New("pubsub: nil subscriber")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s := newSubscriber(fn)
	b.mu.Lock()
	if b.topics[topic] == nil {
		b.topics[topic] = map[*subscriber]struct{}{}
	}
	b.topics[topic][s] = struct{}{}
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
			delete(b.topics[topic], s)
			if len(b.topics[topic]) == 0 {
				delete(b.topics, topic)
			}
			b.mu.Unlock()
			s.close()
		})
	}
	stop = context.AfterFunc(ctx, cancel)
	return cancel, nil
}

func (b *memoryBroker) Describe() Description {
	return Description{Provider: "pubsub.memory"}
}
