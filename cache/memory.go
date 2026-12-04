package cache

import (
	"container/list"
	"context"
	"strconv"
	"sync"
	"sync/atomic"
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
	// used is set by Get under a read lock and cleared by eviction, which
	// gives a used entry a second chance instead of moving it on every hit.
	used atomic.Bool
}

func (e *entry) size() int64 { return int64(len(e.key) + len(e.val)) }

// Caches at least this large are split into memoryShards shards; smaller
// ones keep a single shard, so eviction order stays exact.
const (
	memoryShards       = 64
	minShardedMaxBytes = 1 << 20
)

type shard struct {
	mu    sync.RWMutex
	ll    *list.List
	items map[string]*list.Element
}

type memoryCache struct {
	cfg    memoryConfig
	shards []shard
	mask   uint32
	used   atomic.Int64
}

// Memory returns a bounded in-process cache with least-recently-used
// eviction, approximated per shard by the second-chance (CLOCK) algorithm.
// Keys are spread over shards whose reads share a read lock, so concurrent
// hits never wait on each other.
func Memory(opts ...MemoryOption) Cache {
	cfg := memoryConfig{maxBytes: DefaultMaxBytes, now: time.Now}
	for _, o := range opts {
		o(&cfg)
	}
	n := 1
	if cfg.maxBytes >= minShardedMaxBytes {
		n = memoryShards
	}
	m := &memoryCache{cfg: cfg, shards: make([]shard, n), mask: uint32(n - 1)}
	for i := range m.shards {
		m.shards[i].ll = list.New()
		m.shards[i].items = map[string]*list.Element{}
	}
	return m
}

func (m *memoryCache) shardOf(key string) *shard {
	h := uint32(2166136261)
	for i := 0; i < len(key); i++ {
		h ^= uint32(key[i])
		h *= 16777619
	}
	return &m.shards[h&m.mask]
}

// lookup returns the live entry for key with s read-locked, or nil with s
// unlocked. An expired entry is removed.
func (m *memoryCache) lookup(s *shard, key string) *entry {
	s.mu.RLock()
	el, ok := s.items[key]
	if !ok {
		s.mu.RUnlock()
		return nil
	}
	e := el.Value.(*entry)
	if e.expires.IsZero() || m.cfg.now().Before(e.expires) {
		if !e.used.Load() {
			e.used.Store(true)
		}
		return e
	}
	s.mu.RUnlock()
	s.mu.Lock()
	if el, ok := s.items[key]; ok && el.Value.(*entry) == e {
		m.remove(s, el)
	}
	s.mu.Unlock()
	return nil
}

func (m *memoryCache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	s := m.shardOf(key)
	e := m.lookup(s, key)
	if e == nil {
		return nil, false, nil
	}
	v := append([]byte(nil), e.val...)
	s.mu.RUnlock()
	return v, true, nil
}

// AppendGet implements Appender: it appends the value to dst without
// allocating when dst has room.
func (m *memoryCache) AppendGet(ctx context.Context, dst []byte, key string) ([]byte, bool, error) {
	if err := ctx.Err(); err != nil {
		return dst, false, err
	}
	s := m.shardOf(key)
	e := m.lookup(s, key)
	if e == nil {
		return dst, false, nil
	}
	dst = append(dst, e.val...)
	s.mu.RUnlock()
	return dst, true, nil
}

func (m *memoryCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e := &entry{key: key, val: append([]byte(nil), val...)}
	if ttl > 0 {
		e.expires = m.cfg.now().Add(ttl)
	}
	s := m.shardOf(key)
	s.mu.Lock()
	if el, ok := s.items[key]; ok {
		m.remove(s, el)
	}
	if e.size() > m.cfg.maxBytes {
		s.mu.Unlock()
		return nil
	}
	s.items[key] = s.ll.PushFront(e)
	m.used.Add(e.size())
	m.evict(s, e)
	s.mu.Unlock()
	if m.used.Load() > m.cfg.maxBytes {
		m.evictOthers(s)
	}
	return nil
}

// evict removes entries of the locked shard s, from its back, until the
// cache fits or only keep is left. A used entry is moved to the front with
// its mark cleared, once.
func (m *memoryCache) evict(s *shard, keep *entry) {
	for m.used.Load() > m.cfg.maxBytes {
		el := s.ll.Back()
		if el == nil {
			return
		}
		e := el.Value.(*entry)
		if e == keep {
			if s.ll.Len() == 1 {
				return
			}
			s.ll.MoveToFront(el)
			continue
		}
		if e.used.Load() {
			e.used.Store(false)
			s.ll.MoveToFront(el)
			continue
		}
		m.remove(s, el)
	}
}

// evictOthers evicts from the other shards, one lock at a time, when the
// shard that grew had nothing left to give.
func (m *memoryCache) evictOthers(from *shard) {
	for i := range m.shards {
		if m.used.Load() <= m.cfg.maxBytes {
			return
		}
		s := &m.shards[i]
		if s == from {
			continue
		}
		s.mu.Lock()
		m.evict(s, nil)
		s.mu.Unlock()
	}
}

func (m *memoryCache) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s := m.shardOf(key)
	s.mu.Lock()
	if el, ok := s.items[key]; ok {
		m.remove(s, el)
	}
	s.mu.Unlock()
	return nil
}

func (m *memoryCache) remove(s *shard, el *list.Element) {
	e := s.ll.Remove(el).(*entry)
	delete(s.items, e.key)
	m.used.Add(-e.size())
}

func (m *memoryCache) Describe() Description {
	return Description{Provider: "cache.memory", Settings: map[string]string{
		"max_bytes": strconv.FormatInt(m.cfg.maxBytes, 10),
	}}
}
