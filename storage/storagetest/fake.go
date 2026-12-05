package storagetest

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
)

// FakeStore is an in-memory store with assertions for tests.
type FakeStore struct {
	mem storage.Store
}

var (
	_ storage.Store        = (*FakeStore)(nil)
	_ storage.Lister       = (*FakeStore)(nil)
	_ storage.Copier       = (*FakeStore)(nil)
	_ storage.BatchDeleter = (*FakeStore)(nil)
	_ storage.RangeReader  = (*FakeStore)(nil)
	_ storage.OptionPutter = (*FakeStore)(nil)
	_ storage.MetaStatter  = (*FakeStore)(nil)
)

// Fake returns an empty FakeStore.
func Fake() *FakeStore { return &FakeStore{mem: storage.Memory()} }

// Put stores r at key.
func (f *FakeStore) Put(ctx context.Context, key string, r io.Reader) error {
	return f.mem.Put(ctx, key, r)
}

// Open opens key.
func (f *FakeStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return f.mem.Open(ctx, key)
}

// Stat returns the size and modification time of key.
func (f *FakeStore) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	return f.mem.Stat(ctx, key)
}

// Delete removes key.
func (f *FakeStore) Delete(ctx context.Context, key string) error { return f.mem.Delete(ctx, key) }

// SignedURL returns the in-memory store's URL for key.
func (f *FakeStore) SignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	return f.mem.SignedURL(ctx, key, ttl)
}

// Describe reports the provider storage.fake.
func (f *FakeStore) Describe() storage.Description {
	return storage.Description{Provider: "storage.fake"}
}

// List lists the keys under prefix.
func (f *FakeStore) List(ctx context.Context, prefix string, opts storage.ListOptions) (storage.ListPage, error) {
	return storage.List(ctx, f.mem, prefix, opts)
}

// Copy copies src to dst.
func (f *FakeStore) Copy(ctx context.Context, src, dst string) error {
	return storage.Copy(ctx, f.mem, src, dst)
}

// DeleteMany removes keys.
func (f *FakeStore) DeleteMany(ctx context.Context, keys []string) error {
	return storage.DeleteMany(ctx, f.mem, keys)
}

// OpenRange opens length bytes of key from offset.
func (f *FakeStore) OpenRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, storage.ObjectMeta, error) {
	return storage.OpenRange(ctx, f.mem, key, offset, length)
}

// PutWithOptions stores r at key with opts.
func (f *FakeStore) PutWithOptions(ctx context.Context, key string, r io.Reader, opts storage.PutOptions) (storage.ObjectMeta, error) {
	return storage.PutWithOptions(ctx, f.mem, key, r, opts)
}

// StatMeta returns the full metadata of key.
func (f *FakeStore) StatMeta(ctx context.Context, key string) (storage.ObjectMeta, error) {
	return storage.StatMeta(ctx, f.mem, key)
}

// Keys returns every key under prefix, sorted.
func (f *FakeStore) Keys(prefix string) []string {
	var keys []string
	opts := storage.ListOptions{}
	for {
		page, err := f.List(context.Background(), prefix, opts)
		if err != nil {
			return keys
		}
		for _, o := range page.Objects {
			keys = append(keys, o.Key)
		}
		if page.NextCursor == "" {
			return keys
		}
		opts.Cursor = page.NextCursor
	}
}

func (f *FakeStore) meta(t testing.TB, key string) (storage.ObjectMeta, bool) {
	t.Helper()
	m, err := f.StatMeta(context.Background(), key)
	if errors.Is(err, storage.ErrNotFound) {
		return m, false
	}
	if err != nil {
		t.Fatalf("storagetest: stat %q: %v", key, err)
	}
	return m, true
}

// AssertExists fails the test unless key exists.
func (f *FakeStore) AssertExists(t testing.TB, key string) {
	t.Helper()
	if _, ok := f.meta(t, key); !ok {
		t.Errorf("storage: %q does not exist; keys: %v", key, f.Keys(""))
	}
}

// AssertMissing fails the test if key exists.
func (f *FakeStore) AssertMissing(t testing.TB, key string) {
	t.Helper()
	if _, ok := f.meta(t, key); ok {
		t.Errorf("storage: %q exists", key)
	}
}

// AssertSize fails the test unless key holds want bytes.
func (f *FakeStore) AssertSize(t testing.TB, key string, want int64) {
	t.Helper()
	m, ok := f.meta(t, key)
	if !ok {
		t.Errorf("storage: %q does not exist", key)
		return
	}
	if m.Size != want {
		t.Errorf("storage: %q is %d bytes, want %d", key, m.Size, want)
	}
}

// AssertContentType fails the test unless key has Content-Type want.
func (f *FakeStore) AssertContentType(t testing.TB, key, want string) {
	t.Helper()
	m, ok := f.meta(t, key)
	if !ok {
		t.Errorf("storage: %q does not exist", key)
		return
	}
	if m.ContentType != want {
		t.Errorf("storage: %q has Content-Type %q, want %q", key, m.ContentType, want)
	}
}

// AssertCount fails the test unless want objects are under prefix.
func (f *FakeStore) AssertCount(t testing.TB, prefix string, want int) {
	t.Helper()
	if keys := f.Keys(prefix); len(keys) != want {
		t.Errorf("storage: %d objects under %q, want %d: %v", len(keys), prefix, want, keys)
	}
}

// AssertMetadata fails the test unless key's metadata metaKey is want.
func (f *FakeStore) AssertMetadata(t testing.TB, key, metaKey, want string) {
	t.Helper()
	m, ok := f.meta(t, key)
	if !ok {
		t.Errorf("storage: %q does not exist", key)
		return
	}
	got, has := m.Metadata[metaKey]
	if !has || got != want {
		t.Errorf("storage: %q metadata %q = %q (set %v), want %q", key, metaKey, got, has, want)
	}
}
