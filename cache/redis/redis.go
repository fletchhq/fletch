// Package redis is a cache.Cache backed by Redis or Valkey. Constructing a
// Cache does no I/O; the connection is made on first use.
package redis

import (
	"context"
	"crypto/tls"
	"errors"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/cache"
	goredis "github.com/redis/go-redis/v9"
)

type config struct {
	url      string
	addr     string
	username string
	password string
	db       int
	dbSet    bool
	prefix   string
	tls      *tls.Config
}

// Option configures a Cache.
type Option func(*config)

// URL sets redis:// or rediss:// connection settings. Explicit options given
// after it take precedence.
func URL(u string) Option { return func(c *config) { c.url = u } }

// Addr sets the host:port. The default is localhost:6379.
func Addr(addr string) Option { return func(c *config) { c.addr = addr } }

// Username sets the ACL username.
func Username(name string) Option { return func(c *config) { c.username = name } }

// Password sets the password.
func Password(p string) Option { return func(c *config) { c.password = p } }

// DB selects the logical database number.
func DB(n int) Option {
	return func(c *config) { c.db, c.dbSet = n, true }
}

// Prefix is prepended to every key.
func Prefix(p string) Option { return func(c *config) { c.prefix = p } }

// TLSConfig enables TLS with the given settings.
func TLSConfig(t *tls.Config) Option { return func(c *config) { c.tls = t } }

// Cache is a Redis-backed cache.Cache.
type Cache struct {
	client *goredis.Client
	prefix string
	desc   cache.Description
	err    error
}

// New returns a Cache. It never connects; a bad URL is reported by the first
// operation.
func New(opts ...Option) *Cache {
	var c config
	for _, o := range opts {
		o(&c)
	}
	ro := &goredis.Options{Addr: "localhost:6379"}
	var err error
	if c.url != "" {
		if ro, err = goredis.ParseURL(c.url); err != nil {
			return &Cache{err: errors.New("cache/redis: invalid URL"), desc: cache.Description{Provider: "cache.redis"}}
		}
	}
	if c.addr != "" {
		ro.Addr = c.addr
	}
	if c.username != "" {
		ro.Username = c.username
	}
	if c.password != "" {
		ro.Password = c.password
	}
	if c.dbSet {
		ro.DB = c.db
	}
	if c.tls != nil {
		ro.TLSConfig = c.tls
	}
	settings := map[string]string{
		"addr":   ro.Addr,
		"db":     strconv.Itoa(ro.DB),
		"prefix": c.prefix,
		"tls":    strconv.FormatBool(ro.TLSConfig != nil),
	}
	if ro.Username != "" {
		settings["username"] = ro.Username
	}
	if ro.Password != "" {
		settings["password"] = cache.Redacted
	}
	return &Cache{
		client: goredis.NewClient(ro),
		prefix: c.prefix,
		desc:   cache.Description{Provider: "cache.redis", Settings: settings},
	}
}

func (c *Cache) check(ctx context.Context) error {
	if c.err != nil {
		return c.err
	}
	return ctx.Err()
}

// Get returns the value at key and whether it was found.
func (c *Cache) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if err := c.check(ctx); err != nil {
		return nil, false, err
	}
	v, err := c.client.Get(ctx, c.prefix+key).Bytes()
	if errors.Is(err, goredis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}

// Set stores val at key for ttl; a ttl of zero or less never expires.
func (c *Cache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	if ttl < 0 {
		ttl = 0
	}
	return c.client.Set(ctx, c.prefix+key, val, ttl).Err()
}

// Delete removes key.
func (c *Cache) Delete(ctx context.Context, key string) error {
	if err := c.check(ctx); err != nil {
		return err
	}
	return c.client.Del(ctx, c.prefix+key).Err()
}

// Describe reports the provider and its settings.
func (c *Cache) Describe() cache.Description { return c.desc }

// Close releases the connection pool.
func (c *Cache) Close() error {
	if c.client == nil {
		return nil
	}
	return c.client.Close()
}

var _ cache.Cache = (*Cache)(nil)
