// Package redis is an auth.SessionStore backed by Redis or Valkey.
// Constructing a Store does no I/O; the connection is made on first use.
package redis

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/fletchhq/fletch/auth"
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
	now      func() time.Time
}

// Option configures a Store.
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

// Prefix is prepended to every key. The default is "fletch:".
func Prefix(p string) Option { return func(c *config) { c.prefix = p } }

// TLSConfig enables TLS with the given settings.
func TLSConfig(t *tls.Config) Option { return func(c *config) { c.tls = t } }

// Clock sets the clock used for expiry, for deterministic tests.
func Clock(now func() time.Time) Option {
	return func(c *config) {
		if now != nil {
			c.now = now
		}
	}
}

// Store is a Redis-backed auth.SessionStore.
type Store struct {
	client *goredis.Client
	prefix string
	now    func() time.Time
	desc   auth.Description
	err    error
}

// New returns a Store. It never connects; a bad URL is reported by the first
// operation.
func New(opts ...Option) *Store {
	c := config{prefix: "fletch:", now: time.Now}
	for _, o := range opts {
		o(&c)
	}
	ro := &goredis.Options{Addr: "localhost:6379"}
	if c.url != "" {
		var err error
		if ro, err = goredis.ParseURL(c.url); err != nil {
			return &Store{err: errors.New("auth/redis: invalid URL"), desc: auth.Description{Provider: "auth.redis"}}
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
		settings["password"] = auth.Redacted
	}
	return &Store{
		client: goredis.NewClient(ro),
		prefix: c.prefix,
		now:    c.now,
		desc:   auth.Description{Provider: "auth.redis", Settings: settings},
	}
}

func (s *Store) sessKey(id string) string      { return s.prefix + "session:" + id }
func (s *Store) userKey(subject string) string { return s.prefix + "user:" + subject }

func (s *Store) check(ctx context.Context) error {
	if s.err != nil {
		return s.err
	}
	return ctx.Err()
}

func (s *Store) fetch(ctx context.Context, id string) (auth.Session, bool, error) {
	raw, err := s.client.Get(ctx, s.sessKey(id)).Bytes()
	if errors.Is(err, goredis.Nil) {
		return auth.Session{}, false, nil
	}
	if err != nil {
		return auth.Session{}, false, err
	}
	var sess auth.Session
	if err := json.Unmarshal(raw, &sess); err != nil {
		return auth.Session{}, false, err
	}
	return sess, true, nil
}

func expired(sess auth.Session, now time.Time) bool {
	return !sess.ExpiresAt.IsZero() && !now.Before(sess.ExpiresAt)
}

func (s *Store) Load(ctx context.Context, id string) (auth.Session, error) {
	if err := s.check(ctx); err != nil {
		return auth.Session{}, err
	}
	sess, ok, err := s.fetch(ctx, id)
	if err != nil {
		return auth.Session{}, err
	}
	if !ok {
		return auth.Session{}, auth.ErrNotFound
	}
	if expired(sess, s.now()) {
		_ = s.remove(ctx, sess)
		return auth.Session{}, auth.ErrNotFound
	}
	return sess, nil
}

func (s *Store) Save(ctx context.Context, sess auth.Session) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	old, had, err := s.fetch(ctx, sess.ID)
	if err != nil {
		return err
	}
	var ttl time.Duration
	if !sess.ExpiresAt.IsZero() {
		if ttl = sess.ExpiresAt.Sub(s.now()); ttl <= 0 {
			if had {
				return s.remove(ctx, old)
			}
			return nil
		}
	}
	raw, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	pipe := s.client.TxPipeline()
	if had && old.Subject != sess.Subject {
		pipe.SRem(ctx, s.userKey(old.Subject), sess.ID)
	}
	pipe.Set(ctx, s.sessKey(sess.ID), raw, ttl)
	pipe.SAdd(ctx, s.userKey(sess.Subject), sess.ID)
	_, err = pipe.Exec(ctx)
	return err
}

func (s *Store) remove(ctx context.Context, sess auth.Session) error {
	pipe := s.client.TxPipeline()
	pipe.Del(ctx, s.sessKey(sess.ID))
	pipe.SRem(ctx, s.userKey(sess.Subject), sess.ID)
	_, err := pipe.Exec(ctx)
	return err
}

func (s *Store) Delete(ctx context.Context, id string) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	sess, ok, err := s.fetch(ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	return s.remove(ctx, sess)
}

// DeleteForUser removes every session of subject and its index entry.
func (s *Store) DeleteForUser(ctx context.Context, subject string) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	ids, err := s.client.SMembers(ctx, s.userKey(subject)).Result()
	if err != nil {
		return err
	}
	keys := make([]string, 0, len(ids)+1)
	for _, id := range ids {
		keys = append(keys, s.sessKey(id))
	}
	keys = append(keys, s.userKey(subject))
	return s.client.Del(ctx, keys...).Err()
}

func (s *Store) Describe() auth.Description { return s.desc }

// Close releases the connection pool.
func (s *Store) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

var _ auth.SessionStore = (*Store)(nil)
