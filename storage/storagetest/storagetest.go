// Package storagetest is the conformance suite every storage.Store must pass.
package storagetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
)

var sensitive = regexp.MustCompile(`(?i)secret|password|passwd|token|credential|api.?key|access.?key|private`)

// Run exercises a store from newStore. Each subtest gets a fresh store.
func Run(t *testing.T, newStore func(*testing.T) storage.Store) {
	t.Helper()

	ctx := context.Background()
	read := func(t *testing.T, s storage.Store, key string) []byte {
		t.Helper()
		rc, err := s.Open(ctx, key)
		if err != nil {
			t.Fatalf("Open(%q): %v", key, err)
		}
		defer rc.Close()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatalf("read %q: %v", key, err)
		}
		return b
	}

	t.Run("PutOpenStat", func(t *testing.T) {
		s := newStore(t)
		if err := s.Put(ctx, "a/b/c.txt", bytes.NewReader([]byte("hello"))); err != nil {
			t.Fatal(err)
		}
		if got := read(t, s, "a/b/c.txt"); string(got) != "hello" {
			t.Fatalf("got %q", got)
		}
		info, err := s.Stat(ctx, "a/b/c.txt")
		if err != nil {
			t.Fatal(err)
		}
		if info.Key != "a/b/c.txt" || info.Size != 5 {
			t.Fatalf("info = %+v", info)
		}
		if time.Since(info.ModTime) > time.Hour {
			t.Fatalf("mod time %v", info.ModTime)
		}
	})

	t.Run("EmptyObject", func(t *testing.T) {
		s := newStore(t)
		if err := s.Put(ctx, "empty", bytes.NewReader(nil)); err != nil {
			t.Fatal(err)
		}
		if got := read(t, s, "empty"); len(got) != 0 {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("NotFound", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.Open(ctx, "missing"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("Open err = %v", err)
		}
		if _, err := s.Stat(ctx, "missing/deep"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("Stat err = %v", err)
		}
	})

	t.Run("Overwrite", func(t *testing.T) {
		s := newStore(t)
		for _, v := range []string{"one", "second version"} {
			if err := s.Put(ctx, "k", bytes.NewReader([]byte(v))); err != nil {
				t.Fatal(err)
			}
			if got := read(t, s, "k"); string(got) != v {
				t.Fatalf("got %q want %q", got, v)
			}
		}
		info, _ := s.Stat(ctx, "k")
		if info.Size != int64(len("second version")) {
			t.Fatalf("size %d", info.Size)
		}
	})

	t.Run("Delete", func(t *testing.T) {
		s := newStore(t)
		if err := s.Put(ctx, "k", bytes.NewReader([]byte("x"))); err != nil {
			t.Fatal(err)
		}
		if err := s.Delete(ctx, "k"); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Open(ctx, "k"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("after delete err = %v", err)
		}
		if err := s.Delete(ctx, "k"); err != nil {
			t.Fatalf("second delete: %v", err)
		}
	})

	t.Run("InvalidKeys", func(t *testing.T) {
		s := newStore(t)
		for _, key := range []string{"", "/abs", "../escape", "a/../../escape", "a/./b", "a//b", `a\b`, "a/..", "nul\x00byte"} {
			if err := s.Put(ctx, key, bytes.NewReader([]byte("x"))); !errors.Is(err, storage.ErrInvalidKey) {
				t.Errorf("Put(%q) err = %v, want ErrInvalidKey", key, err)
			}
			if _, err := s.Open(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
				t.Errorf("Open(%q) err = %v, want ErrInvalidKey", key, err)
			}
			if _, err := s.Stat(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
				t.Errorf("Stat(%q) err = %v, want ErrInvalidKey", key, err)
			}
			if err := s.Delete(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
				t.Errorf("Delete(%q) err = %v, want ErrInvalidKey", key, err)
			}
		}
	})

	t.Run("CanceledContext", func(t *testing.T) {
		s := newStore(t)
		c, cancel := context.WithCancel(ctx)
		cancel()
		if err := s.Put(c, "k", bytes.NewReader([]byte("x"))); !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
		if _, err := s.Stat(ctx, "k"); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("canceled Put left an object: %v", err)
		}
	})

	t.Run("ReaderErrorLeavesNoObject", func(t *testing.T) {
		s := newStore(t)
		if err := s.Put(ctx, "k", bytes.NewReader([]byte("old"))); err != nil {
			t.Fatal(err)
		}
		boom := errors.New("boom")
		r := io.MultiReader(bytes.NewReader([]byte("partial")), errReader{boom})
		if err := s.Put(ctx, "k", r); !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		if got := read(t, s, "k"); string(got) != "old" {
			t.Fatalf("failed Put clobbered object: %q", got)
		}
	})

	t.Run("SignedURL", func(t *testing.T) {
		s := newStore(t)
		_ = s.Put(ctx, "k", bytes.NewReader([]byte("x")))
		u, err := s.SignedURL(ctx, "k", time.Minute)
		if err != nil && !errors.Is(err, storage.ErrUnsupported) {
			t.Fatalf("err = %v", err)
		}
		if err == nil && u == "" {
			t.Fatal("empty URL without error")
		}
	})

	t.Run("Concurrent", func(t *testing.T) {
		s := newStore(t)
		var wg sync.WaitGroup
		errs := make(chan error, 64)
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				key := fmt.Sprintf("dir/%d", i)
				for j := range 10 {
					want := fmt.Sprintf("v-%d-%d", i, j)
					if err := s.Put(ctx, key, bytes.NewReader([]byte(want))); err != nil {
						errs <- err
						return
					}
					rc, err := s.Open(ctx, key)
					if err != nil {
						errs <- err
						return
					}
					b, _ := io.ReadAll(rc)
					rc.Close()
					if string(b) != want {
						errs <- fmt.Errorf("key %s got %q want %q", key, b, want)
						return
					}
				}
			}()
		}
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 40 {
					if err := s.Put(ctx, "shared", bytes.NewReader(bytes.Repeat([]byte("ab"), 1024))); err != nil {
						errs <- err
						return
					}
					rc, err := s.Open(ctx, "shared")
					if err != nil {
						if errors.Is(err, storage.ErrNotFound) {
							continue
						}
						errs <- err
						return
					}
					b, _ := io.ReadAll(rc)
					rc.Close()
					if len(b) != 2048 {
						errs <- fmt.Errorf("torn read: %d bytes", len(b))
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Error(err)
		}
	})

	t.Run("DescribeRedaction", func(t *testing.T) {
		d := newStore(t).Describe()
		if d.Provider == "" {
			t.Fatal("empty provider")
		}
		for k, v := range d.Settings {
			if sensitive.MatchString(k) && v != storage.Redacted && v != "" {
				t.Errorf("setting %q leaks value %q", k, v)
			}
			if sensitive.MatchString(v) && v != storage.Redacted {
				t.Errorf("setting %q value %q looks like a secret", k, v)
			}
		}
	})
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }
