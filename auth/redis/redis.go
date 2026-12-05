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

// Load returns the session with id, or auth.ErrNotFound when it is missing
// or expired.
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

// noExpiry is the index score of a session without an expiry. It is far past
// any real millisecond timestamp.
const noExpiry int64 = 100_000_000_000_000

// saveScript stores the session and maintains the user's index in one step:
// it drops the id from the previous owner's index, adds it to the new one,
// prunes expired members, and bounds the index key's lifetime to its longest
// member.
var saveScript = goredis.NewScript(saveBody)

// touchScript is saveScript guarded by a compare-and-set: it writes only
// while the session key still holds ARGV[7], the value Touch read, so a
// session deleted or replaced in between is never written back.
var touchScript = goredis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[7] then return 0 end
` + saveBody)

const saveBody = `
local id, raw, ttl, score, now, noexp = ARGV[1], ARGV[2], tonumber(ARGV[3]), ARGV[4], ARGV[5], ARGV[6]
if KEYS[3] ~= "" then redis.call('ZREM', KEYS[3], id) end
if ttl > 0 then redis.call('SET', KEYS[1], raw, 'PX', ttl) else redis.call('SET', KEYS[1], raw) end
redis.call('ZADD', KEYS[2], score, id)
redis.call('ZREMRANGEBYSCORE', KEYS[2], '-inf', now)
local top = redis.call('ZREVRANGE', KEYS[2], 0, 0, 'WITHSCORES')
local function num(v)
  local m, e = string.match(v, '^([%d%.]+)e%+?(%d+)$')
  if m then return tonumber(m) * 10 ^ tonumber(e) end
  return tonumber(v)
end
if #top < 2 then
  redis.call('DEL', KEYS[2])
  return 1
end
local maxScore = num(top[2])
if maxScore >= tonumber(noexp) then
  redis.call('PERSIST', KEYS[2])
else
  redis.call('PEXPIRE', KEYS[2], string.format('%.0f', maxScore - tonumber(now)))
end
return 1
`

// deleteScript deletes session keys that still belong to the subject and
// removes only the processed ids from the subject's index, so sessions added
// concurrently are never lost and ids reused by another user are left alone.
// With no ids in ARGV[3..] it processes the whole index.
var deleteScript = goredis.NewScript(`
local prefix, subject = ARGV[1], ARGV[2]
local ids = {}
for i = 3, #ARGV do ids[#ids + 1] = ARGV[i] end
if #ids == 0 then ids = redis.call('ZRANGE', KEYS[1], 0, -1) end
for _, id in ipairs(ids) do
  local key = prefix .. id
  local raw = redis.call('GET', key)
  if raw then
    local ok, sess = pcall(cjson.decode, raw)
    if ok and type(sess) == 'table' and sess.subject == subject then redis.call('DEL', key) end
  end
  redis.call('ZREM', KEYS[1], id)
end
return #ids
`)

// Save stores sess and adds it to its subject's index.
func (s *Store) Save(ctx context.Context, sess auth.Session) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	old, had, err := s.fetch(ctx, sess.ID)
	if err != nil {
		return err
	}
	now := s.now()
	var ttl time.Duration
	score := noExpiry
	if !sess.ExpiresAt.IsZero() {
		if ttl = sess.ExpiresAt.Sub(now); ttl <= 0 {
			if had {
				return s.remove(ctx, old)
			}
			return nil
		}
		if ttl < time.Millisecond {
			ttl = time.Millisecond
		}
		score = max(sess.ExpiresAt.UnixMilli(), now.UnixMilli()+1)
	}
	raw, err := json.Marshal(sess)
	if err != nil {
		return err
	}
	oldIdx := ""
	if had && old.Subject != sess.Subject {
		oldIdx = s.userKey(old.Subject)
	}
	return saveScript.Run(ctx, s.client,
		[]string{s.sessKey(sess.ID), s.userKey(sess.Subject), oldIdx},
		sess.ID, raw, ttl.Milliseconds(), score, now.UnixMilli(), noExpiry,
	).Err()
}

// touchAttempts bounds how often Touch retries after a concurrent Save
// changed the session between its read and its write.
const touchAttempts = 5

// Touch sets the expiry of an existing session, keeping its TTL and the
// user's index in step. It never recreates a deleted session: a missing or
// expired id is auth.ErrNotFound.
func (s *Store) Touch(ctx context.Context, id string, exp time.Time) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	for range touchAttempts {
		raw, err := s.client.Get(ctx, s.sessKey(id)).Bytes()
		if errors.Is(err, goredis.Nil) {
			return auth.ErrNotFound
		}
		if err != nil {
			return err
		}
		var sess auth.Session
		if err := json.Unmarshal(raw, &sess); err != nil {
			return err
		}
		now := s.now()
		if expired(sess, now) {
			_ = s.remove(ctx, sess)
			return auth.ErrNotFound
		}
		sess.ExpiresAt = exp
		var ttl time.Duration
		score := noExpiry
		if !exp.IsZero() {
			if ttl = exp.Sub(now); ttl <= 0 {
				return s.remove(ctx, sess)
			}
			if ttl < time.Millisecond {
				ttl = time.Millisecond
			}
			score = max(exp.UnixMilli(), now.UnixMilli()+1)
		}
		next, err := json.Marshal(sess)
		if err != nil {
			return err
		}
		n, err := touchScript.Run(ctx, s.client,
			[]string{s.sessKey(id), s.userKey(sess.Subject), ""},
			id, next, ttl.Milliseconds(), score, now.UnixMilli(), noExpiry, raw,
		).Int()
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
	}
	return errors.New("auth/redis: session changed concurrently during Touch")
}

func (s *Store) remove(ctx context.Context, sess auth.Session) error {
	return deleteScript.Run(ctx, s.client, []string{s.userKey(sess.Subject)},
		s.sessKey(""), sess.Subject, sess.ID).Err()
}

// Delete removes the session with id and its index entry.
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

// DeleteForUser removes every session of subject and its index entries.
func (s *Store) DeleteForUser(ctx context.Context, subject string) error {
	if err := s.check(ctx); err != nil {
		return err
	}
	return deleteScript.Run(ctx, s.client, []string{s.userKey(subject)}, s.sessKey(""), subject).Err()
}

// DeleteByUser removes every session of userID. It is DeleteForUser under
// the auth.UserSessionStore name.
func (s *Store) DeleteByUser(ctx context.Context, userID string) error {
	return s.DeleteForUser(ctx, userID)
}

// ListByUser returns the live sessions of userID from the user's index, so it
// never scans the keyspace. Members whose session key has expired are
// skipped.
func (s *Store) ListByUser(ctx context.Context, userID string) ([]auth.Session, error) {
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	//nolint:staticcheck // SA1019: ZRANGE BYSCORE needs Redis 6.2; ZRANGEBYSCORE also serves older servers.
	ids, err := s.client.ZRangeByScore(ctx, s.userKey(userID), &goredis.ZRangeBy{
		Min: "(" + strconv.FormatInt(s.now().UnixMilli(), 10), Max: "+inf",
	}).Result()
	if err != nil {
		return nil, err
	}
	var out []auth.Session
	for _, id := range ids {
		sess, ok, err := s.fetch(ctx, id)
		if err != nil {
			return nil, err
		}
		if !ok || sess.Subject != userID || expired(sess, s.now()) {
			continue
		}
		out = append(out, sess)
	}
	auth.SortSessions(out)
	return out, nil
}

// Describe reports the provider and its settings.
func (s *Store) Describe() auth.Description { return s.desc }

// Close releases the connection pool.
func (s *Store) Close() error {
	if s.client == nil {
		return nil
	}
	return s.client.Close()
}

var (
	_ auth.UserSessionStore = (*Store)(nil)
	_ auth.SessionToucher   = (*Store)(nil)
)
