package storage_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/storagetest"
)

func TestMemory(t *testing.T) {
	storagetest.Run(t, func(*testing.T) storage.Store { return storage.Memory() })
}

func TestDisk(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storage.Store {
		t.Helper()
		return storage.Disk(t.TempDir())
	})
}

func TestDiskLazyAndNoTempLeftovers(t *testing.T) {
	root := filepath.Join(t.TempDir(), "not-yet")
	s := storage.Disk(root)
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("constructor touched disk: %v", err)
	}
	if err := s.Put(context.Background(), "x/y", bytes.NewReader([]byte("1"))); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "x"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".put-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
	if d := s.Describe(); d.Provider != "storage.disk" {
		t.Fatalf("provider %q", d.Provider)
	}
}

func TestDiskTraversalWritesNothingOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	s := storage.Disk(root)
	if err := s.Put(context.Background(), "../"+filepath.Base(outside)+"/f", bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("expected traversal rejection")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote outside root: %v", entries)
	}
}

func TestProviders(t *testing.T) {
	if got := storage.Memory().Describe().Provider; got != "storage.memory" {
		t.Fatal(got)
	}
}

func TestDiskSymlinkCannotEscapeRoot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root := filepath.Join(base, "root")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{root, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "esc")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	s := storage.Disk(root)

	for _, key := range []string{"esc/secret", "link"} {
		if rc, err := s.Open(ctx, key); err == nil {
			rc.Close()
			t.Fatalf("Open(%q) escaped the root", key)
		}
		if _, err := s.Stat(ctx, key); err == nil {
			t.Fatalf("Stat(%q) escaped the root", key)
		}
	}
	if err := s.Put(ctx, "esc/new", bytes.NewReader([]byte("x"))); err == nil {
		t.Fatal("Put through symlinked dir escaped the root")
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); err == nil {
		t.Fatal("Put wrote outside the root")
	}
	if err := s.Delete(ctx, "esc/secret"); err == nil {
		t.Fatal("Delete through symlinked dir escaped the root")
	}
	if b, err := os.ReadFile(secret); err != nil || string(b) != "secret" {
		t.Fatalf("outside file changed: %q %v", b, err)
	}
	entries, _ := os.ReadDir(outside)
	if len(entries) != 1 {
		t.Fatalf("outside dir has %d entries", len(entries))
	}
}
