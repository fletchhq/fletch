// Package redis is a ratelimit.Store that counts requests in Redis or Valkey,
// so every app instance shares one set of limits. Each Allow is one atomic
// Lua call.
package redis

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fletchhq/fletch/router/ratelimit"
	goredis "github.com/redis/go-redis/v9"
)

// allow counts one request against KEYS[1] unless ARGV[1] requests were
// already counted in the window, which starts at the first request and lasts
// ARGV[2] milliseconds. It returns {allowed, count, ttl_ms}.
var allow = goredis.NewScript(`
local limit = tonumber(ARGV[1])
local window = tonumber(ARGV[2])
local count = tonumber(redis.call('GET', KEYS[1]) or '0')
if count >= limit then
  local ttl = redis.call('PTTL', KEYS[1])
  if ttl < 0 then
    redis.call('PEXPIRE', KEYS[1], window)
    ttl = window
  end
  return {0, count, ttl}
end
count = redis.call('INCR', KEYS[1])
if count == 1 then
  redis.call('PEXPIRE', KEYS[1], window)
end
local ttl = redis.call('PTTL', KEYS[1])
if ttl < 0 then
  redis.call('PEXPIRE', KEYS[1], window)
  ttl = window
end
return {1, count, ttl}
`)

// Store is a Redis-backed ratelimit.Store.
type Store struct {
	client goredis.Scripter
	prefix string
	now    func() time.Time
}

var _ ratelimit.Store = (*Store)(nil)

// Option configures a Store.
type Option func(*Store)

// Prefix is prepended to every key. Default "fletch:ratelimit:".
func Prefix(p string) Option { return func(s *Store) { s.prefix = p } }

// New returns a Store over client, which a *redis.Client, *redis.ClusterClient
// or any other go-redis client satisfies. It does no I/O.
func New(client goredis.Scripter, opts ...Option) *Store {
	s := &Store{client: client, prefix: "fletch:ratelimit:", now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Allow implements ratelimit.Store.
func (s *Store) Allow(ctx context.Context, key string, limit int, window time.Duration) (ratelimit.Result, error) {
	if limit <= 0 || window <= 0 {
		return ratelimit.Result{}, errors.New("ratelimit/redis: limit and window must be positive")
	}
	ms := window.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	raw, err := allow.Run(ctx, s.client, []string{s.prefix + key}, limit, ms).Slice()
	if err != nil {
		return ratelimit.Result{}, fmt.Errorf("ratelimit/redis: %w", err)
	}
	if len(raw) != 3 {
		return ratelimit.Result{}, errors.New("ratelimit/redis: unexpected script reply")
	}
	ok, _ := raw[0].(int64)
	count, _ := raw[1].(int64)
	ttl, _ := raw[2].(int64)
	reset := time.Duration(ttl) * time.Millisecond
	res := ratelimit.Result{
		Allowed:   ok == 1,
		Limit:     limit,
		Remaining: max(limit-int(count), 0),
		Reset:     s.now().Add(reset),
	}
	if !res.Allowed {
		res.RetryAfter = reset
	}
	return res, nil
}
