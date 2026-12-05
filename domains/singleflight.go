package domains

import (
	"container/list"
	"context"
	"sync"
	"time"
)

// flight runs one lookup per key at a time; later callers for the same key
// wait for the first one's result.
type flight struct {
	mu    sync.Mutex
	calls map[string]*call
}

type call struct {
	done chan struct{}
	d    Domain
	err  error
}

// do runs fn for key unless a call for key is in progress. fn runs with a
// context that keeps ctx's values but not its cancellation, so one caller
// giving up does not fail the others; each caller stops waiting when its
// own ctx ends.
func (f *flight) do(ctx context.Context, key string, fn func(context.Context) (Domain, error)) (Domain, error) {
	f.mu.Lock()
	c, ok := f.calls[key]
	if !ok {
		if f.calls == nil {
			f.calls = map[string]*call{}
		}
		c = &call{done: make(chan struct{})}
		f.calls[key] = c
		go func() {
			defer func() {
				f.mu.Lock()
				delete(f.calls, key)
				f.mu.Unlock()
				close(c.done)
			}()
			c.d, c.err = fn(context.WithoutCancel(ctx))
		}()
	}
	f.mu.Unlock()
	select {
	case <-c.done:
		return c.d, c.err
	case <-ctx.Done():
		return Domain{}, ctx.Err()
	}
}

// lru is a size-bounded least-recently-used map with per-entry expiry.
// Its caller holds the lock.
type lru struct {
	max   int
	ll    *list.List
	items map[string]*list.Element
}

type lruEntry struct {
	key string
	d   Domain
	exp time.Time
}

func newLRU(max int) *lru {
	return &lru{max: max, ll: list.New(), items: map[string]*list.Element{}}
}

func (c *lru) get(key string, now time.Time) (Domain, bool) {
	el, ok := c.items[key]
	if !ok {
		return Domain{}, false
	}
	e := el.Value.(*lruEntry)
	if !now.Before(e.exp) {
		c.ll.Remove(el)
		delete(c.items, key)
		return Domain{}, false
	}
	c.ll.MoveToFront(el)
	return e.d, true
}

func (c *lru) put(key string, d Domain, exp time.Time) {
	if c.max <= 0 {
		return
	}
	if el, ok := c.items[key]; ok {
		el.Value = &lruEntry{key: key, d: d, exp: exp}
		c.ll.MoveToFront(el)
		return
	}
	c.items[key] = c.ll.PushFront(&lruEntry{key: key, d: d, exp: exp})
	for c.ll.Len() > c.max {
		old := c.ll.Back()
		c.ll.Remove(old)
		delete(c.items, old.Value.(*lruEntry).key)
	}
}

func (c *lru) remove(key string) {
	if el, ok := c.items[key]; ok {
		c.ll.Remove(el)
		delete(c.items, key)
	}
}

func (c *lru) len() int { return c.ll.Len() }
