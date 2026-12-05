package plugin

import (
	"context"
	"os"
	"path/filepath"
	"sync"
)

// DiskCache is a BuildCache stored in a directory, with concurrent callers
// of the same key sharing one run.
type DiskCache struct {
	dir      string
	mu       sync.Mutex
	inflight map[Key]*cacheCall
}

type cacheCall struct {
	done chan struct{}
	out  []byte
	err  error
}

// FileCache returns a BuildCache rooted at dir (".crest/cache" standalone).
func FileCache(dir string) *DiskCache {
	return &DiskCache{dir: dir, inflight: map[Key]*cacheCall{}}
}

func (c *DiskCache) path(key Key) string {
	k := string(key)
	if len(k) < 3 {
		return filepath.Join(c.dir, k)
	}
	return filepath.Join(c.dir, k[:2], k)
}

// Do returns the output cached on disk for key, or runs fn and caches its
// output. Concurrent calls for the same key share one run.
func (c *DiskCache) Do(ctx context.Context, key Key, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		select {
		case <-call.done:
			return call.out, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &cacheCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	call.out, call.err = c.load(ctx, key, fn)
	close(call.done)

	c.mu.Lock()
	delete(c.inflight, key)
	c.mu.Unlock()
	return call.out, call.err
}

func (c *DiskCache) load(ctx context.Context, key Key, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	p := c.path(key)
	if b, err := os.ReadFile(p); err == nil {
		return b, nil
	}
	out, err := fn(ctx)
	if err != nil {
		return nil, err
	}
	if err := writeAtomic(p, out); err != nil {
		return nil, err
	}
	return out, nil
}
