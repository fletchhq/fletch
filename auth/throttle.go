package auth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"
)

// ErrTooManyAttempts is LoginThrottle.Allow refusing a login attempt.
var ErrTooManyAttempts = errors.New("auth: too many login attempts")

// ThrottleStore keeps LoginThrottle's failure counters. Each key counts
// failures in a window that starts with its first failure. Implementations
// must be safe for concurrent use; Redis or Postgres versions are a few
// lines over INCR with PEXPIREAT or an upsert.
type ThrottleStore interface {
	// Failures returns the failures recorded for key and when the count
	// ends; a key with no count, or one that ended by now, has zero.
	Failures(ctx context.Context, key string, now time.Time) (n int, until time.Time, err error)
	// AddFailure adds one failure to key and returns the new count and its
	// end. A key with no live count starts at 1 and ends at now+window.
	AddFailure(ctx context.Context, key string, now time.Time, window time.Duration) (n int, until time.Time, err error)
	// Extend moves the end of key's count to until when that is later.
	Extend(ctx context.Context, key string, until time.Time) error
	// Reset clears key.
	Reset(ctx context.Context, key string) error
}

// LoginThrottle limits failed logins. It counts failures per normalized
// email and client IP pair, so one attacker cannot lock a user out from
// everywhere, and, with WithIPLimit, per IP across every email, which
// catches credential stuffing. After WithMaxAttempts failures a key is
// refused for WithLockout.
//
// Call Allow before checking the password, RecordFailure when it is wrong
// (or the user does not exist), and Reset after a successful login.
type LoginThrottle struct {
	store   ThrottleStore
	max     int
	ipMax   int
	window  time.Duration
	lockout time.Duration
	now     func() time.Time
}

// ThrottleOption configures a LoginThrottle.
type ThrottleOption func(*LoginThrottle)

// WithMaxAttempts sets the failures allowed per email and IP in a window.
// The default is 5.
func WithMaxAttempts(n int) ThrottleOption { return func(t *LoginThrottle) { t.max = n } }

// WithIPLimit also limits failures from one IP across all emails to n per
// window. The default, 0, has no per-IP limit; set it above the number of
// users that share an office or carrier NAT.
func WithIPLimit(n int) ThrottleOption { return func(t *LoginThrottle) { t.ipMax = n } }

// WithWindow sets how long failures count. The default is 15 minutes.
func WithWindow(d time.Duration) ThrottleOption { return func(t *LoginThrottle) { t.window = d } }

// WithLockout sets how long a key is refused after the failure that reached
// its limit. The default is the window.
func WithLockout(d time.Duration) ThrottleOption { return func(t *LoginThrottle) { t.lockout = d } }

// WithThrottleClock sets the clock. The default is time.Now.
func WithThrottleClock(now func() time.Time) ThrottleOption {
	return func(t *LoginThrottle) {
		if now != nil {
			t.now = now
		}
	}
}

// WithThrottleStore sets where counters live, such as Redis shared by every
// replica. The default is NewMemoryThrottleStore(100000), per process.
func WithThrottleStore(s ThrottleStore) ThrottleOption {
	return func(t *LoginThrottle) { t.store = s }
}

// NewLoginThrottle returns a LoginThrottle.
func NewLoginThrottle(opts ...ThrottleOption) (*LoginThrottle, error) {
	t := &LoginThrottle{max: 5, window: 15 * time.Minute, now: time.Now}
	for _, o := range opts {
		o(t)
	}
	if t.store == nil {
		t.store = NewMemoryThrottleStore(100000)
	}
	if t.lockout == 0 {
		t.lockout = t.window
	}
	if t.max < 1 || t.ipMax < 0 || t.window <= 0 || t.lockout < 0 {
		return nil, errors.New("auth: NewLoginThrottle needs a positive WithMaxAttempts and WithWindow, and no negative WithIPLimit or WithLockout")
	}
	return t, nil
}

// normalizeEmail is the form of an email that LoginThrottle counts.
func normalizeEmail(email string) string { return strings.ToLower(strings.TrimSpace(email)) }

func (t *LoginThrottle) pairKey(email, ip string) string {
	sum := sha256.Sum256([]byte(normalizeEmail(email)))
	return "login:pair:" + hex.EncodeToString(sum[:16]) + ":" + ip
}

func ipKey(ip string) string { return "login:ip:" + ip }

// Allow reports whether a login for email from ip may be tried. When it may
// not, it returns ErrTooManyAttempts and how long until it may.
func (t *LoginThrottle) Allow(ctx context.Context, email, ip string) (time.Duration, error) {
	now := t.now()
	var wait time.Duration
	check := func(key string, limit int) error {
		n, until, err := t.store.Failures(ctx, key, now)
		if err != nil {
			return err
		}
		if n >= limit {
			wait = max(wait, until.Sub(now))
		}
		return nil
	}
	if err := check(t.pairKey(email, ip), t.max); err != nil {
		return 0, err
	}
	if t.ipMax > 0 {
		if err := check(ipKey(ip), t.ipMax); err != nil {
			return 0, err
		}
	}
	if wait > 0 {
		return wait, ErrTooManyAttempts
	}
	return 0, nil
}

// RecordFailure counts a failed login for email from ip.
func (t *LoginThrottle) RecordFailure(ctx context.Context, email, ip string) error {
	now := t.now()
	add := func(key string, limit int) error {
		n, _, err := t.store.AddFailure(ctx, key, now, t.window)
		if err != nil || n < limit {
			return err
		}
		return t.store.Extend(ctx, key, now.Add(t.lockout))
	}
	if err := add(t.pairKey(email, ip), t.max); err != nil {
		return err
	}
	if t.ipMax > 0 {
		return add(ipKey(ip), t.ipMax)
	}
	return nil
}

// Reset clears the failures of email from ip, after a successful login.
// The per-IP count is kept: one good password must not reset a credential
// stuffing run.
func (t *LoginThrottle) Reset(ctx context.Context, email, ip string) error {
	return t.store.Reset(ctx, t.pairKey(email, ip))
}

type throttleEntry struct {
	n     int
	until time.Time
}

type memoryThrottle struct {
	mu      sync.Mutex
	max     int
	m       map[string]throttleEntry
	lastGC  time.Time
	gcEvery time.Duration
}

// NewMemoryThrottleStore returns an in-process ThrottleStore that holds at
// most maxKeys counters. When it is full it drops ended counters, then the
// counter with the fewest failures, so locked keys go last.
func NewMemoryThrottleStore(maxKeys int) ThrottleStore {
	return &memoryThrottle{max: max(maxKeys, 1), m: map[string]throttleEntry{}, gcEvery: time.Minute}
}

func (s *memoryThrottle) Failures(ctx context.Context, key string, now time.Time) (int, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return 0, time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	if !ok || !now.Before(e.until) {
		return 0, time.Time{}, nil
	}
	return e.n, e.until, nil
}

func (s *memoryThrottle) AddFailure(ctx context.Context, key string, now time.Time, window time.Duration) (int, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return 0, time.Time{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[key]
	if !ok || !now.Before(e.until) {
		if !ok {
			s.makeRoom(now)
		}
		e = throttleEntry{until: now.Add(window)}
	}
	e.n++
	s.m[key] = e
	return e.n, e.until, nil
}

// makeRoom keeps the map under its cap before a new key is added.
func (s *memoryThrottle) makeRoom(now time.Time) {
	if len(s.m) < s.max && now.Sub(s.lastGC) < s.gcEvery {
		return
	}
	s.lastGC = now
	for k, e := range s.m {
		if !now.Before(e.until) {
			delete(s.m, k)
		}
	}
	if len(s.m) < s.max {
		return
	}
	victim, low := "", 0
	for k, e := range s.m {
		if victim == "" || e.n < low {
			victim, low = k, e.n
			if low <= 1 {
				break
			}
		}
	}
	delete(s.m, victim)
}

func (s *memoryThrottle) Extend(ctx context.Context, key string, until time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.m[key]; ok && until.After(e.until) {
		e.until = until
		s.m[key] = e
	}
	return nil
}

func (s *memoryThrottle) Reset(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
	return nil
}
