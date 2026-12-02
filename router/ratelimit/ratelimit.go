// Package ratelimit is fixed-window HTTP rate limiting middleware with a
// pluggable store: in memory for one node, or an app-provided Store backed
// by a shared cache across nodes.
package ratelimit

import (
	"container/heap"
	"context"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Result is the state of one key after a request was counted.
type Result struct {
	Allowed    bool
	Limit      int
	Remaining  int
	Reset      time.Time
	RetryAfter time.Duration
}

// Store counts requests per key in fixed windows. Allow counts one request
// against key, unless the window's limit is already reached.
type Store interface {
	Allow(ctx context.Context, key string, limit int, window time.Duration) (Result, error)
}

// Option configures New.
type Option func(*config)

type config struct {
	store     Store
	key       func(*http.Request) string
	methods   []string
	onLimited http.Handler
}

// WithStore sets the store. Limiters that share a store must use keys that
// do not collide, for example by prefixing them in WithKeyFunc. Default: a
// new MemoryStore per limiter.
func WithStore(s Store) Option {
	return func(c *config) { c.store = s }
}

// WithKeyFunc sets how a request maps to a key. An empty key is not
// limited. Default: ClientIP.
func WithKeyFunc(f func(*http.Request) string) Option {
	return func(c *config) { c.key = f }
}

// WithMethods limits only requests with these methods, such as
// http.MethodPost for form posts. Default: every method.
func WithMethods(methods ...string) Option {
	return func(c *config) { c.methods = methods }
}

// WithOnLimited sets the handler for a limited request. The rate limit
// headers and Retry-After are already set when it runs. Default: a plain
// 429 Too Many Requests.
func WithOnLimited(h http.Handler) Option {
	return func(c *config) { c.onLimited = h }
}

// New returns middleware that allows limit requests per key in each window.
// It sets X-RateLimit-Limit, X-RateLimit-Remaining and X-RateLimit-Reset
// (Unix seconds) on every counted request, and Retry-After (seconds) when
// limited. A store error answers 500: a limiter that fails open would stop
// protecting the routes it guards.
func New(limit int, window time.Duration, opts ...Option) func(http.Handler) http.Handler {
	if limit <= 0 || window <= 0 {
		panic("ratelimit: limit and window must be positive")
	}
	cfg := config{key: ClientIP}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.store == nil {
		cfg.store = NewMemoryStore()
	}
	if cfg.onLimited == nil {
		cfg.onLimited = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, http.StatusText(http.StatusTooManyRequests), http.StatusTooManyRequests)
		})
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if cfg.methods != nil && !slices.Contains(cfg.methods, r.Method) {
				next.ServeHTTP(w, r)
				return
			}
			key := cfg.key(r)
			if key == "" {
				next.ServeHTTP(w, r)
				return
			}
			res, err := cfg.store.Allow(r.Context(), key, limit, window)
			if err != nil {
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
			h := w.Header()
			h.Set("X-RateLimit-Limit", strconv.Itoa(res.Limit))
			h.Set("X-RateLimit-Remaining", strconv.Itoa(max(res.Remaining, 0)))
			h.Set("X-RateLimit-Reset", strconv.FormatInt(res.Reset.Unix(), 10))
			if !res.Allowed {
				h.Set("Retry-After", strconv.Itoa(int(math.Ceil(res.RetryAfter.Seconds()))))
				cfg.onLimited.ServeHTTP(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ClientIP returns the host of r.RemoteAddr. It trusts no forwarding
// header: behind a proxy, rewrite RemoteAddr in a trusted middleware or
// pass a WithKeyFunc that reads the proxy's header.
func ClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

const sweepEvery = time.Minute

// DefaultMaxKeys is the most keys a MemoryStore holds unless WithMaxKeys
// says otherwise.
const DefaultMaxKeys = 65_536

// MemoryStore is a Store for one process. Expired windows are swept at most
// once a minute, during Allow, so memory follows the keys seen recently. It
// holds at most WithMaxKeys keys: a new key at capacity first drops expired
// windows, then the window closest to its reset, whose key starts over.
type MemoryStore struct {
	mu        sync.Mutex
	now       func() time.Time
	maxKeys   int
	entries   map[string]*window
	byReset   resetHeap
	nextSweep time.Time
}

type window struct {
	key   string
	count int
	reset time.Time
	index int
}

type resetHeap []*window

func (h resetHeap) Len() int           { return len(h) }
func (h resetHeap) Less(i, j int) bool { return h[i].reset.Before(h[j].reset) }
func (h resetHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *resetHeap) Push(x any) {
	w := x.(*window)
	w.index = len(*h)
	*h = append(*h, w)
}
func (h *resetHeap) Pop() any {
	old := *h
	w := old[len(old)-1]
	old[len(old)-1] = nil
	*h = old[:len(old)-1]
	return w
}

// MemoryOption configures NewMemoryStore.
type MemoryOption func(*MemoryStore)

// WithClock sets the store's clock. Default: time.Now.
func WithClock(now func() time.Time) MemoryOption {
	return func(s *MemoryStore) { s.now = now }
}

// WithMaxKeys caps how many keys the store holds, so a flood of distinct
// keys cannot grow it without bound. Default: DefaultMaxKeys.
func WithMaxKeys(n int) MemoryOption {
	return func(s *MemoryStore) {
		if n > 0 {
			s.maxKeys = n
		}
	}
}

// NewMemoryStore returns an empty MemoryStore.
func NewMemoryStore(opts ...MemoryOption) *MemoryStore {
	s := &MemoryStore{now: time.Now, maxKeys: DefaultMaxKeys, entries: map[string]*window{}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Allow implements Store.
func (s *MemoryStore) Allow(_ context.Context, key string, limit int, d time.Duration) (Result, error) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweep(now)
	e, ok := s.entries[key]
	switch {
	case !ok:
		s.makeRoom(now)
		e = &window{key: key, reset: now.Add(d)}
		s.entries[key] = e
		heap.Push(&s.byReset, e)
	case !now.Before(e.reset):
		e.count, e.reset = 0, now.Add(d)
		heap.Fix(&s.byReset, e.index)
	}
	res := Result{Limit: limit, Reset: e.reset}
	if e.count < limit {
		e.count++
		res.Allowed = true
	} else {
		res.RetryAfter = e.reset.Sub(now)
	}
	res.Remaining = limit - e.count
	return res, nil
}

func (s *MemoryStore) makeRoom(now time.Time) {
	for len(s.entries) >= s.maxKeys {
		oldest := heap.Pop(&s.byReset).(*window)
		delete(s.entries, oldest.key)
		if now.Before(oldest.reset) {
			return
		}
	}
	for len(s.byReset) > 0 && !now.Before(s.byReset[0].reset) {
		delete(s.entries, heap.Pop(&s.byReset).(*window).key)
	}
}

func (s *MemoryStore) sweep(now time.Time) {
	if now.Before(s.nextSweep) {
		return
	}
	for len(s.byReset) > 0 && !now.Before(s.byReset[0].reset) {
		delete(s.entries, heap.Pop(&s.byReset).(*window).key)
	}
	s.nextSweep = now.Add(sweepEvery)
}
