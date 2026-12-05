package totp

import (
	"context"
	"sync"
)

// ReplayStore remembers the last time step each key (a user ID) used.
// Implementations must make Use atomic: two concurrent calls with the same
// step must not both succeed. A database implementation is a conditional
// update, for example
//
//	UPDATE users SET totp_last_step = $2 WHERE id = $1 AND (totp_last_step IS NULL OR totp_last_step < $2)
//
// that reports success when one row changed.
type ReplayStore interface {
	// Use records step for key and reports true when step is greater than
	// the last step recorded for key, or when there is none.
	Use(ctx context.Context, key string, step int64) (bool, error)
}

// MemoryReplayStore is a ReplayStore for a single process.
type MemoryReplayStore struct {
	mu   sync.Mutex
	last map[string]int64
}

// NewMemoryReplayStore returns an empty MemoryReplayStore.
func NewMemoryReplayStore() *MemoryReplayStore {
	return &MemoryReplayStore{last: map[string]int64{}}
}

// Use implements ReplayStore.
func (s *MemoryReplayStore) Use(_ context.Context, key string, step int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if last, ok := s.last[key]; ok && step <= last {
		return false, nil
	}
	s.last[key] = step
	return true, nil
}
