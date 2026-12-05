package domains

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type memStore map[string]Domain

func (m memStore) Lookup(_ context.Context, h string) (Domain, error) {
	if d, ok := m[h]; ok {
		return d, nil
	}
	return Domain{}, ErrNotFound
}

// countStore counts lookups per host and can block them on a gate or fail
// them.
type countStore struct {
	inner Store
	mu    sync.Mutex
	calls map[string]int
	total atomic.Int64
	gate  chan struct{}
	err   error
}

func newCountStore(ds ...Domain) *countStore {
	m := memStore{}
	for _, d := range ds {
		m[d.Host] = d
	}
	return &countStore{inner: m, calls: map[string]int{}}
}

func (s *countStore) Lookup(ctx context.Context, h string) (Domain, error) {
	s.total.Add(1)
	s.mu.Lock()
	s.calls[h]++
	s.mu.Unlock()
	if s.gate != nil {
		<-s.gate
	}
	if s.err != nil {
		return Domain{}, s.err
	}
	return s.inner.Lookup(ctx, h)
}

func (s *countStore) n(h string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[h]
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func active(h string) Domain { return Domain{Host: h, State: StateActive, Token: tok} }

func TestResolverTTLs(t *testing.T) {
	s := newCountStore(active("shop.brand.com"))
	clk := &clock{t: time.Unix(1_700_000_000, 0)}
	r := NewResolver(s, WithClock(clk.now), WithPositiveTTL(time.Minute), WithNegativeTTL(10*time.Second))
	ctx := t.Context()

	for range 3 {
		if d, err := r.Resolve(ctx, "Shop.Brand.com."); err != nil || d.Host != "shop.brand.com" {
			t.Fatalf("Resolve = %+v, %v", d, err)
		}
		if _, err := r.Resolve(ctx, "nope.brand.com"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Resolve(unknown) = %v", err)
		}
	}
	if s.n("shop.brand.com") != 1 || s.n("nope.brand.com") != 1 {
		t.Fatalf("calls = %v, want one each while cached", s.calls)
	}

	clk.add(10 * time.Second)
	_, _ = r.Resolve(ctx, "nope.brand.com")
	_, _ = r.Resolve(ctx, "shop.brand.com")
	if s.n("nope.brand.com") != 2 || s.n("shop.brand.com") != 1 {
		t.Fatalf("after negative TTL calls = %v", s.calls)
	}
	clk.add(50 * time.Second)
	_, _ = r.Resolve(ctx, "shop.brand.com")
	if s.n("shop.brand.com") != 2 {
		t.Fatalf("after positive TTL calls = %v", s.calls)
	}
}

func TestResolverInvalidate(t *testing.T) {
	s := newCountStore(active("shop.brand.com"))
	r := NewResolver(s)
	ctx := t.Context()
	_, _ = r.Resolve(ctx, "shop.brand.com")
	_, _ = r.Resolve(ctx, "new.brand.com")
	s.inner.(memStore)["new.brand.com"] = active("new.brand.com")
	r.Invalidate("SHOP.brand.com")
	r.Invalidate("new.brand.com.")
	_, _ = r.Resolve(ctx, "shop.brand.com")
	if d, err := r.Resolve(ctx, "new.brand.com"); err != nil || d.State != StateActive {
		t.Fatalf("after Invalidate: %+v, %v", d, err)
	}
	if s.n("shop.brand.com") != 2 || s.n("new.brand.com") != 2 {
		t.Fatalf("calls = %v", s.calls)
	}
}

// A lookup that read the store before an Invalidate must not cache what it
// read, or a suspension published mid-lookup would be lost until the TTL.
func TestResolverInvalidateDuringLookup(t *testing.T) {
	s := newCountStore(active("shop.brand.com"))
	s.gate = make(chan struct{})
	r := NewResolver(s)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = r.Resolve(context.Background(), "shop.brand.com")
	}()
	for s.n("shop.brand.com") == 0 {
		time.Sleep(time.Millisecond)
	}
	r.Invalidate("shop.brand.com")
	close(s.gate)
	<-done
	s.gate = nil
	_, _ = r.Resolve(t.Context(), "shop.brand.com")
	if got := s.n("shop.brand.com"); got != 2 {
		t.Fatalf("calls = %d, want 2: the stale read was cached", got)
	}
}

func TestResolverStoreErrorsNotCached(t *testing.T) {
	s := newCountStore(active("shop.brand.com"))
	s.err = errors.New("db down")
	r := NewResolver(s)
	for range 2 {
		if _, err := r.Resolve(t.Context(), "shop.brand.com"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("err = %v", err)
		}
	}
	if s.n("shop.brand.com") != 2 {
		t.Fatalf("calls = %d", s.n("shop.brand.com"))
	}
}

func TestResolverRejectsInvalidHostsWithoutLookup(t *testing.T) {
	s := newCountStore()
	r := NewResolver(s)
	for _, h := range []string{"", "10.0.0.1", "::1", "[::1]", "bücher.example", "a..b", "-a.com", "shop.brand.com:443", "a_b.com", "x.123"} {
		if _, err := r.Resolve(t.Context(), h); !errors.Is(err, ErrInvalidHost) {
			t.Errorf("Resolve(%q) = %v, want ErrInvalidHost", h, err)
		}
	}
	if n := s.total.Load(); n != 0 {
		t.Fatalf("store lookups = %d", n)
	}
}

func TestResolverScanIsBounded(t *testing.T) {
	const realHost = "shop.brand.com"
	s := newCountStore(active(realHost))
	r := NewResolver(s, WithMaxEntries(16, 100))
	ctx := t.Context()
	if _, err := r.Resolve(ctx, realHost); err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(1, 2))
	hosts := make([]string, 10_000)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("scan-%016x.example.net", rng.Uint64())
	}
	for _, h := range hosts {
		if _, err := r.Resolve(ctx, h); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Resolve(%s) = %v", h, err)
		}
	}
	if _, err := r.Resolve(ctx, realHost); err != nil {
		t.Fatal(err)
	}
	if got := s.n(realHost); got != 1 {
		t.Fatalf("real domain looked up %d times: the scan evicted it", got)
	}
	if got := s.total.Load(); got != 10_001 {
		t.Fatalf("store lookups = %d, want one per distinct host", got)
	}
	r.mu.Lock()
	pos, neg := r.pos.len(), r.neg.len()
	r.mu.Unlock()
	if pos != 1 || neg != 100 {
		t.Fatalf("cache sizes = %d, %d; want 1, 100", pos, neg)
	}
}

func TestResolverDefaultNegativeCacheAbsorbsRepeatScan(t *testing.T) {
	s := newCountStore()
	r := NewResolver(s)
	hosts := make([]string, 10_000)
	for i := range hosts {
		hosts[i] = fmt.Sprintf("h%d.example.net", i)
	}
	for range 2 {
		for _, h := range hosts {
			_, _ = r.Resolve(t.Context(), h)
		}
	}
	if got := s.total.Load(); got != 10_000 {
		t.Fatalf("store lookups = %d, want 10000 (second pass cached)", got)
	}
}

func TestResolverSingleflight(t *testing.T) {
	s := newCountStore(active("shop.brand.com"))
	s.gate = make(chan struct{})
	r := NewResolver(s)
	var wg sync.WaitGroup
	var bad atomic.Int64
	for range 200 {
		wg.Go(func() {
			if d, err := r.Resolve(context.Background(), "shop.brand.com"); err != nil || d.Host != "shop.brand.com" {
				bad.Add(1)
			}
		})
	}
	for s.n("shop.brand.com") == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond)
	close(s.gate)
	wg.Wait()
	if got := s.n("shop.brand.com"); got != 1 || bad.Load() != 0 {
		t.Fatalf("store lookups = %d, failures = %d; want 1, 0", got, bad.Load())
	}
}

func TestResolverWaiterContext(t *testing.T) {
	s := newCountStore(active("shop.brand.com"))
	s.gate = make(chan struct{})
	r := NewResolver(s)
	leader := make(chan error, 1)
	go func() {
		_, err := r.Resolve(context.Background(), "shop.brand.com")
		leader <- err
	}()
	for s.n("shop.brand.com") == 0 {
		time.Sleep(time.Millisecond)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.Resolve(ctx, "shop.brand.com"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled waiter = %v", err)
	}
	close(s.gate)
	if err := <-leader; err != nil {
		t.Fatalf("leader = %v", err)
	}
}

func TestMiddleware(t *testing.T) {
	s := newCountStore(
		active("shop.brand.com"),
		Domain{Host: "slow.brand.com", State: StateDegraded},
		Domain{Host: "new.brand.com", State: StatePendingDNS},
		Domain{Host: "ready.brand.com", State: StateVerified},
		Domain{Host: "off.brand.com", State: StateSuspended},
	)
	r := NewResolver(s)
	next := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		d, ok := FromContext(req.Context())
		if !ok {
			t.Error("no domain in context")
		}
		fmt.Fprint(w, "served "+d.Host)
	})
	serve := func(h http.Handler, host string) *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/", nil)
		req.Host = host
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	h := r.Middleware()(next)
	for host, want := range map[string]int{
		"shop.brand.com":       200,
		"SHOP.Brand.com.:8443": 200,
		"slow.brand.com":       200,
		"new.brand.com":        404,
		"ready.brand.com":      404,
		"off.brand.com":        404,
		"unknown.brand.com":    404,
		"10.0.0.1:80":          404,
		"[::1]:80":             404,
		"":                     404,
		"shop.brand.com:":      404,
		"shop.brand.com:x":     404,
	} {
		if rec := serve(h, host); rec.Code != want {
			t.Errorf("Host %q = %d, want %d", host, rec.Code, want)
		}
	}
	if rec := serve(h, "shop.brand.com:8443"); rec.Body.String() != "served shop.brand.com" {
		t.Errorf("body = %q", rec.Body.String())
	}
	if n := s.n("10.0.0.1"); n != 0 {
		t.Errorf("IP host reached the store")
	}

	custom := r.Middleware(WithNotFound(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusMisdirectedRequest)
	})))(next)
	if rec := serve(custom, "off.brand.com"); rec.Code != http.StatusMisdirectedRequest {
		t.Errorf("WithNotFound: %d", rec.Code)
	}

	failing := newCountStore()
	failing.err = errors.New("db down")
	if rec := serve(NewResolver(failing).Middleware()(next), "shop.brand.com"); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("store failure: %d, want 503", rec.Code)
	}

	if _, ok := FromContext(context.Background()); ok {
		t.Error("FromContext on a bare context")
	}
}
