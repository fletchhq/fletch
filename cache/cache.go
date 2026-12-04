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

// Appender is implemented by caches that can copy a value into a buffer the
// caller owns, such as Memory, so reading many values costs no allocation
// per value.
type Appender interface {
	// AppendGet appends the value of key to dst and returns the extended
	// slice and true, or dst unchanged and false for a missing or expired
	// key.
	AppendGet(ctx context.Context, dst []byte, key string) ([]byte, bool, error)
}

// AppendGet appends the value of key in c to dst, through Appender when c
// implements it and through Get otherwise.
func AppendGet(ctx context.Context, c Cache, dst []byte, key string) ([]byte, bool, error) {
	if a, ok := c.(Appender); ok {
		return a.AppendGet(ctx, dst, key)
	}
	v, ok, err := c.Get(ctx, key)
	if !ok || err != nil {
		return dst, ok, err
	}
	return append(dst, v...), true, nil
}
