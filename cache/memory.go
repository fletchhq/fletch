package cache

import (
	"container/list"
	"context"
	"strconv"
	"sync"
	"time"
)

// DefaultMaxBytes is the default bound of the in-memory cache.
const DefaultMaxBytes = 64 << 20

type memoryConfig struct {
	maxBytes int64
	now      func() time.Time
}

// MemoryOption configures Memory.
type MemoryOption func(*memoryConfig)

// WithMaxBytes bounds the total size of keys and values. Values of zero or
// less keep the default.
func WithMaxBytes(n int64) MemoryOption {
	return func(c *memoryConfig) {
		if n > 0 {
			c.maxBytes = n
		}
	}
}

// WithClock sets the clock used for expiry, for deterministic tests.
func WithClock(now func() time.Time) MemoryOption {
	return func(c *memoryConfig) {
		if now != nil {
			c.now = now
		}
	}
}

type entry struct {
	key     string
	val     []byte
	expires time.Time
}

func (e *entry) size() int64 { return int64(len(e.key) + len(e.val)) }

type memoryCache struct {
	cfg   memoryConfig
	mu    sync.Mutex
	ll    *list.List
	items map[string]*list.Element
	used  int64
}

// Memory returns a bounded in-process LRU cache.
func Memory(opts ...MemoryOption) Cache {
	cfg := memoryConfig{maxBytes: DefaultMaxBytes, now: time.Now}
	for _, o := range opts {
		o(&cfg)
	}
	return &memoryCache{cfg: cfg, ll: list.New(), items: map[string]*list.Element{}}
}

func (m *memoryCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	el, ok := m.items[key]
	if !ok {
		return nil, false, nil
	}
	e := el.Value.(*entry)
	if !e.expires.IsZero() && !m.cfg.now().Before(e.expires) {
		m.remove(el)
		return nil, false, nil
	}
	m.ll.MoveToFront(el)
	return append([]byte(nil), e.val...), true, nil
}

func (m *memoryCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e := &entry{key: key, val: append([]byte(nil), val...)}
	if ttl > 0 {
		e.expires = m.cfg.now().Add(ttl)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.items[key]; ok {
		m.remove(el)
	}
	if e.size() > m.cfg.maxBytes {
		return nil
	}
	m.items[key] = m.ll.PushFront(e)
	m.used += e.size()
	for m.used > m.cfg.maxBytes {
		m.remove(m.ll.Back())
	}
	return nil
}

func (m *memoryCache) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.items[key]; ok {
		m.remove(el)
	}
	return nil
}

func (m *memoryCache) remove(el *list.Element) {
	e := m.ll.Remove(el).(*entry)
	delete(m.items, e.key)
	m.used -= e.size()
}

func (m *memoryCache) Describe() Description {
	return Description{Provider: "cache.memory", Settings: map[string]string{
		"max_bytes": strconv.FormatInt(m.cfg.maxBytes, 10),
	}}
}
