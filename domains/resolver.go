package domains

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Resolver looks hosts up in a Store through two bounded caches: found
// domains (any state) and unknown hosts. They are separate so that a scan
// of random names fills only the negative cache and never evicts a real
// domain. Concurrent misses for one host share one Store.Lookup.
type Resolver struct {
	store  Store
	posTTL time.Duration
	negTTL time.Duration
	now    func() time.Time

	mu  sync.Mutex
	pos *lru
	neg *lru
	// gen counts invalidations, so a lookup that started before one does
	// not cache what it read.
	gen uint64

	flight flight
}

// ResolverOption configures a Resolver.
type ResolverOption func(*Resolver)

// WithPositiveTTL sets how long a found domain is cached. Default 60s.
func WithPositiveTTL(d time.Duration) ResolverOption { return func(r *Resolver) { r.posTTL = d } }

// WithNegativeTTL sets how long an unknown host is cached. Default 30s.
func WithNegativeTTL(d time.Duration) ResolverOption { return func(r *Resolver) { r.negTTL = d } }

// WithMaxEntries bounds the found and unknown caches. Default 100,000 and
// 10,000. Zero disables that cache.
func WithMaxEntries(pos, neg int) ResolverOption {
	return func(r *Resolver) { r.pos, r.neg = newLRU(pos), newLRU(neg) }
}

// WithClock sets the clock the caches expire by, for tests.
func WithClock(now func() time.Time) ResolverOption { return func(r *Resolver) { r.now = now } }

// NewResolver returns a Resolver over s.
func NewResolver(s Store, opts ...ResolverOption) *Resolver {
	r := &Resolver{
		store:  s,
		posTTL: 60 * time.Second,
		negTTL: 30 * time.Second,
		now:    time.Now,
		pos:    newLRU(100_000),
		neg:    newLRU(10_000),
	}
	for _, o := range opts {
		o(r)
	}
	return r
}

// Resolve returns the domain for host in any state, or ErrNotFound. host
// is lower-cased and one trailing dot is dropped; a name that is not a
// valid DNS host or is an IP literal returns ErrInvalidHost without a
// Store lookup. Store errors other than ErrNotFound are returned and not
// cached.
func (r *Resolver) Resolve(ctx context.Context, host string) (Domain, error) {
	h, ok := askHost(host)
	if !ok {
		return Domain{}, ErrInvalidHost
	}
	return r.resolve(ctx, h)
}

func (r *Resolver) resolve(ctx context.Context, h string) (Domain, error) {
	r.mu.Lock()
	now := r.now()
	if d, ok := r.pos.get(h, now); ok {
		r.mu.Unlock()
		return d, nil
	}
	if _, ok := r.neg.get(h, now); ok {
		r.mu.Unlock()
		return Domain{}, ErrNotFound
	}
	r.mu.Unlock()
	return r.flight.do(ctx, h, func(ctx context.Context) (Domain, error) {
		r.mu.Lock()
		gen := r.gen
		r.mu.Unlock()
		d, err := r.store.Lookup(ctx, h)
		r.mu.Lock()
		defer r.mu.Unlock()
		if gen != r.gen {
			return d, err
		}
		switch {
		case err == nil:
			r.pos.put(h, d, r.now().Add(r.posTTL))
		case errors.Is(err, ErrNotFound):
			r.neg.put(h, Domain{}, r.now().Add(r.negTTL))
		}
		return d, err
	})
}

// Invalidate drops host from both caches. Wire it to the event a domain
// change publishes so every replica sees the change before the TTL ends.
func (r *Resolver) Invalidate(host string) {
	h, ok := askHost(host)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gen++
	if ok {
		r.pos.remove(h)
		r.neg.remove(h)
	}
}

// MiddlewareOption configures Resolver.Middleware.
type MiddlewareOption func(*middleware)

type middleware struct {
	notFound http.Handler
}

// WithNotFound sets the handler for requests whose host is not a serving
// domain. Default: a plain 404.
func WithNotFound(h http.Handler) MiddlewareOption {
	return func(m *middleware) { m.notFound = h }
}

type ctxKey struct{}

// FromContext returns the domain Middleware attached to ctx.
func FromContext(ctx context.Context) (Domain, bool) {
	d, ok := ctx.Value(ctxKey{}).(Domain)
	return d, ok
}

// Middleware serves a request only when its Host is an active or degraded
// domain, which it attaches to the request context (see FromContext).
// Invalid, unknown, and non-serving hosts get the WithNotFound handler; a
// Store failure gets a 503.
func (r *Resolver) Middleware(opts ...MiddlewareOption) func(http.Handler) http.Handler {
	m := middleware{notFound: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, http.StatusText(http.StatusNotFound), http.StatusNotFound)
	})}
	for _, o := range opts {
		o(&m)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			h, ok := requestHost(req.Host)
			if !ok {
				m.notFound.ServeHTTP(w, req)
				return
			}
			d, err := r.resolve(req.Context(), h)
			switch {
			case err == nil && d.Serving():
				next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), ctxKey{}, d)))
			case err == nil, errors.Is(err, ErrNotFound):
				m.notFound.ServeHTTP(w, req)
			default:
				http.Error(w, http.StatusText(http.StatusServiceUnavailable), http.StatusServiceUnavailable)
			}
		})
	}
}
