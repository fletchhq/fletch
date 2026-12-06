package fletch

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/fletchhq/fletch/live"
)

// liveEntry is a Live page as Live returns it. A page is built before any
// app serves it, so it joins the app's set on its first request; a page
// with no requests has no sessions to close.
type liveEntry struct {
	*live.Handler
}

func (e *liveEntry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if a := AppFrom(r.Context()); a != nil {
		a.lives.add(e.Handler)
	}
	e.Handler.ServeHTTP(w, liveRequest(r))
}

// liveSet is the Live pages an app has served.
type liveSet struct {
	mu sync.Mutex
	m  map[*live.Handler]struct{}
}

func (s *liveSet) add(h *live.Handler) {
	s.mu.Lock()
	if s.m == nil {
		s.m = map[*live.Handler]struct{}{}
	}
	s.m[h] = struct{}{}
	s.mu.Unlock()
}

func (s *liveSet) list() []*live.Handler {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*live.Handler, 0, len(s.m))
	for h := range s.m {
		out = append(out, h)
	}
	return out
}

func (s *liveSet) shutdown(ctx context.Context) error {
	hs := s.list()
	errs := make([]error, len(hs))
	var wg sync.WaitGroup
	for i, h := range hs {
		wg.Go(func() { errs[i] = h.Shutdown(ctx) })
	}
	wg.Wait()
	return errors.Join(errs...)
}

// EvictLiveBinding ends the Live sessions bound to key on every Live page
// the app serves (see live.Handler.EvictBinding) and returns how many it
// ended. SessionCookies from App.SessionCookie call it for every session
// they log out or revoke.
func (a *App) EvictLiveBinding(key string) int {
	n := 0
	for _, h := range a.lives.list() {
		n += h.EvictBinding(key)
	}
	return n
}
