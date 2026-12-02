// Package cache is Fletch's byte cache contract with a bounded in-process LRU
// and a table-backed store over an app-supplied *sql.DB. It depends on
// nothing outside the standard library; Redis lives in cache/redis.
package cache

import (
	"context"
	"time"
)

// Redacted replaces secret setting values in a Description.
const Redacted = "[redacted]"

// Description is what a Cache reports about itself for `fletch ax inspect`.
// Settings are already redacted.
type Description struct {
	Provider string            `json:"provider"`
	Settings map[string]string `json:"settings,omitempty"`
}

// Cache stores byte values by key with an optional time to live.
// Implementations must not do I/O in their constructors.
type Cache interface {
	// Get returns the value and true, or false for a missing or expired key.
	Get(ctx context.Context, key string) ([]byte, bool, error)
	// Set stores val. A ttl of zero or less means the entry never expires.
	Set(ctx context.Context, key string, val []byte, ttl time.Duration) error
	// Delete removes the key. Deleting a missing key is not an error.
	Delete(ctx context.Context, key string) error
	// Describe reports the provider for AX inspection.
	Describe() Description
}
