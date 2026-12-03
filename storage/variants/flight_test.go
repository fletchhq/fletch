package variants_test

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/variants"
)

// gatedStore counts Opens and holds each one until release is closed.
type gatedStore struct {
	*countingStore
	release chan struct{}
}

func (g *gatedStore) Open(ctx context.Context, k string) (io.ReadCloser, error) {
	g.opens.Add(1)
	select {
	case <-g.release:
		return g.Store.Open(ctx, k)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func gatedEnv(t *testing.T, mut func(*variants.Config)) (*env, *gatedStore) {
	t.Helper()
	g := &gatedStore{release: make(chan struct{})}
	e := newEnv(t, func(c *variants.Config) {
		g.countingStore = &countingStore{Store: storage.Memory()}
		c.Sources = storage.NewManager("photos", g)
		if mut != nil {
			mut(c)
		}
	})
	e.src = g.countingStore
	return e, g
}

func waitOpens(t *testing.T, g *gatedStore, n int32) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for g.opens.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("opens = %d, want %d", g.opens.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestConcurrentMissesShareOneGeneration(t *testing.T) {
	e, g := gatedEnv(t, nil)
	e.put(t, "a.png", pngOf(t, 64, 64))
	tr := variants.Transform{Mode: variants.ResizeToFill, Width: 16, Height: 16}

	first, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := e.svc.Process(first, "photos", "a.png", tr)
		firstErr <- err
	}()
	waitOpens(t, g, 1)
	cancel()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller err = %v", err)
	}

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	keys := make([]string, n)
	for i := range n {
		wg.Go(func() {
			res, err := e.svc.Process(context.Background(), "photos", "a.png", tr)
			errs[i], keys[i] = err, res.Key
		})
	}
	time.Sleep(50 * time.Millisecond)
	if got := g.opens.Load(); got != 1 {
		t.Fatalf("%d source reads for one variant key, want 1", got)
	}
	close(g.release)
	wg.Wait()
	for i := range n {
		if errs[i] != nil || keys[i] != keys[0] {
			t.Fatalf("caller %d: key %q err %v", i, keys[i], errs[i])
		}
	}
	if got := g.opens.Load(); got != 1 {
		t.Fatalf("%d source reads, want 1", got)
	}
	if img, _ := e.decode(t, keys[0]); img.Bounds().Dx() != 16 {
		t.Fatalf("cached variant is %v", img.Bounds())
	}
}

func TestGenerationConcurrencyIsBounded(t *testing.T) {
	e, g := gatedEnv(t, func(c *variants.Config) { c.MaxConcurrent = 1 })
	e.put(t, "a.png", pngOf(t, 64, 64))
	var wg sync.WaitGroup
	for w := range 4 {
		wg.Go(func() {
			tr := variants.Transform{Mode: variants.ResizeToFill, Width: 8 + w, Height: 8}
			if _, err := e.svc.Process(context.Background(), "photos", "a.png", tr); err != nil {
				t.Error(err)
			}
		})
	}
	waitOpens(t, g, 1)
	time.Sleep(50 * time.Millisecond)
	if got := g.opens.Load(); got != 1 {
		t.Fatalf("%d generations ran at once with MaxConcurrent 1", got)
	}
	close(g.release)
	wg.Wait()
	if got := g.opens.Load(); got != 4 {
		t.Fatalf("opens = %d, want 4", got)
	}
}
