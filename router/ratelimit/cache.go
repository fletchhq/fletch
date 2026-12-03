package ratelimit

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"sync"
	"time"
)

// Cache is the part of a byte cache that CacheStore needs. Any
// fletch/cache.Cache satisfies it: the in-process LRU, cache/redis, or
// cache/postgres.
type Cache interface {
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
}

// CacheStore is a Store over a Cache. Each window is one entry that holds the
// count and the reset time, and expires with the window.
//
// Counts are best-effort on a cache that evicts: if the cache drops a
// counter before its window ends, the count resets and the limit is not
// enforced for that window. Counts are otherwise exact within one CacheStore
// instance. A Cache has no atomic increment, so nodes that share a remote
// cache can each admit a request in the same instant and lose one count: the
// limit is approximate across nodes. Use ratelimit/postgres, or
// ratelimit/redis on a deployment that does not evict rate-limit keys, where
// the limit must hold strictly under eviction or across replicas.
type CacheStore struct {
	cache  Cache
	prefix string
	now    func() time.Time
	seed   maphash.Seed
	locks  [64]sync.Mutex
}

// CacheOption configures NewCacheStore.
type CacheOption func(*CacheStore)

// WithCachePrefix is prepended to every key. Default "ratelimit:".
func WithCachePrefix(p string) CacheOption {
	return func(s *CacheStore) { s.prefix = p }
}

// WithCacheClock sets the store's clock. Default: time.Now.
func WithCacheClock(now func() time.Time) CacheOption {
	return func(s *CacheStore) { s.now = now }
}

// NewCacheStore returns a CacheStore over c. It does no I/O.
func NewCacheStore(c Cache, opts ...CacheOption) *CacheStore {
	s := &CacheStore{cache: c, prefix: "ratelimit:", now: time.Now, seed: maphash.MakeSeed()}
	for _, o := range opts {
		o(s)
	}
	return s
}

var _ Store = (*CacheStore)(nil)

const cacheEntrySize = 16

// Allow implements Store.
func (s *CacheStore) Allow(ctx context.Context, key string, limit int, d time.Duration) (Result, error) {
	if limit <= 0 || d <= 0 {
		return Result{}, errors.New("ratelimit: limit and window must be positive")
	}
	key = s.prefix + key
	mu := &s.locks[maphash.String(s.seed, key)%uint64(len(s.locks))]
	mu.Lock()
	defer mu.Unlock()

	now := s.now()
	raw, ok, err := s.cache.Get(ctx, key)
	if err != nil {
		return Result{}, fmt.Errorf("ratelimit: cache get: %w", err)
	}
	count, reset := 0, now.Add(d)
	if ok && len(raw) == cacheEntrySize {
		c := int(binary.BigEndian.Uint64(raw[:8]))
		r := time.Unix(0, int64(binary.BigEndian.Uint64(raw[8:])))
		if now.Before(r) {
			count, reset = c, r
		}
	}
	res := Result{Limit: limit, Reset: reset}
	if count >= limit {
		res.RetryAfter = reset.Sub(now)
		return res, nil
	}
	count++
	res.Allowed = true
	res.Remaining = limit - count
	var buf [cacheEntrySize]byte
	binary.BigEndian.PutUint64(buf[:8], uint64(count))
	binary.BigEndian.PutUint64(buf[8:], uint64(reset.UnixNano()))
	if err := s.cache.Set(ctx, key, buf[:], max(reset.Sub(now), time.Millisecond)); err != nil {
		return Result{}, fmt.Errorf("ratelimit: cache set: %w", err)
	}
	return res, nil
}
