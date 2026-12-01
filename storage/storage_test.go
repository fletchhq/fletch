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
	storagetest.Run(t, func(t *testing.T) storage.Store { return storage.Disk(t.TempDir()) })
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
