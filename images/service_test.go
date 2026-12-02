package images_test

import (
	"context"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
)

func TestCacheControlByRefKind(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: []int{20}, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{"a.png": {Data: photo}})),
		images.WithSource(images.KindStored, images.StorageSource(opener{"a.png": photo})),
		images.WithAuthorizer(images.AuthorizerFunc(func(context.Context, images.Ref) error { return nil })),
	)
	for _, tt := range []struct {
		kind, want string
	}{
		{"static", "public, max-age=31536000, immutable"},
		{"stored", "private, no-store"},
	} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rec, httptest.NewRequest(method, "/_fletch/img/p/p/20/png/"+tt.kind+"/a.png", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s %s = %d", method, tt.kind, rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != tt.want {
				t.Errorf("%s %s: Cache-Control = %q, want %q", method, tt.kind, got, tt.want)
			}
		}
	}
}

func TestServiceMaxInt64ByteLimit(t *testing.T) {
	svc := images.New(
		images.WithMaxBytes(math.MaxInt64),
		images.WithPresets(images.Preset{Name: "p", Widths: []int{8}, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{"a.png": {Data: imagestest.Photo(t, "png", 16, 16)}})),
	)
	if rec := fetch(svc.Handler(), "/_fletch/img/p/p/8/png/static/a.png"); rec.Code != http.StatusOK {
		t.Fatalf("GET with a MaxInt64 byte limit = %d: %s", rec.Code, rec.Body)
	}
}

func TestVariantReadersClosedWhenFlightFindsCachedVariant(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	inner := images.MemoryVariants()
	newSvc := func(store images.VariantStore) images.Service {
		return images.New(
			images.WithPresets(images.Preset{Name: "p", Widths: []int{20}, Formats: []images.Format{images.PNG}}),
			images.WithVariants(store),
			images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{"a.png": {Data: photo}})),
		)
	}
	const target = "/_fletch/img/p/p/20/png/static/a.png"
	if rec := fetch(newSvc(inner).Handler(), target); rec.Code != http.StatusOK {
		t.Fatalf("warm-up = %d", rec.Code)
	}

	store := &trackingStore{VariantStore: inner, misses: 1}
	if rec := fetch(newSvc(store).Handler(), target); rec.Code != http.StatusOK {
		t.Fatalf("GET = %d", rec.Code)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.opened) < 2 {
		t.Fatalf("store handed out %d readers; the test needs the in-flight re-check to hit", len(store.opened))
	}
	for i, rc := range store.opened {
		if !rc.closed {
			t.Errorf("reader %d of %d was never closed", i+1, len(store.opened))
		}
	}
}

// trackingStore reports ErrNotFound for its first misses Gets, then serves
// from the wrapped store and records whether each reader is closed.
type trackingStore struct {
	images.VariantStore
	mu     sync.Mutex
	misses int
	opened []*trackedReader
}

func (s *trackingStore) Get(ctx context.Context, key images.VariantKey) (io.ReadCloser, images.Info, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.misses > 0 {
		s.misses--
		return nil, images.Info{}, images.ErrNotFound
	}
	rc, info, err := s.VariantStore.Get(ctx, key)
	if err != nil {
		return nil, info, err
	}
	tr := &trackedReader{ReadCloser: rc}
	s.opened = append(s.opened, tr)
	return tr, info, nil
}

type trackedReader struct {
	io.ReadCloser
	closed bool
}

func (r *trackedReader) Close() error {
	r.closed = true
	return r.ReadCloser.Close()
}

func fetch(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}
