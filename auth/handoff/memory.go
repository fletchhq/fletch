package handoff

import (
	"context"
	"sync"
	"time"
)

const minPruneAt = 1024

// MemoryStore is a NonceStore for a single process. Expired nonces are
// pruned as new ones arrive, so it holds at most about twice the number of
// nonces still within their TTL. Use a shared store when several replicas
// redeem tokens. The zero value is ready.
type MemoryStore struct {
	mu      sync.Mutex
	used    map[string]time.Time
	pruneAt int
	now     func() time.Time
}

var _ NonceStore = (*MemoryStore)(nil)

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{}
}

// Consume implements NonceStore.
func (s *MemoryStore) Consume(_ context.Context, nonce string, ttl time.Duration) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.used == nil {
		s.used, s.pruneAt = map[string]time.Time{}, minPruneAt
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if until, ok := s.used[nonce]; ok && now.Before(until) {
		return false, nil
	}
	if len(s.used) >= s.pruneAt {
		for n, until := range s.used {
			if !now.Before(until) {
				delete(s.used, n)
			}
		}
		s.pruneAt = max(minPruneAt, 2*len(s.used))
	}
	s.used[nonce] = now.Add(ttl)
	return true, nil
}

// Len returns the number of nonces held, expired ones included until the
// next prune.
func (s *MemoryStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.used)
}
