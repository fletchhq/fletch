package fletch

import (
	"testing"

	"github.com/fletchhq/fletch/storage"
)

func TestStorageManagerWiring(t *testing.T) {
	if a := New(); a.StorageManager() != nil || a.Storage() == nil || a.Storage().Describe().Provider != "storage.disk" {
		t.Fatalf("default app: manager %v, storage %v", a.StorageManager(), a.Storage())
	}

	mem := storage.Memory()
	a := New(WithStorage(mem))
	m := a.StorageManager()
	if m == nil || m.DefaultName() != "default" || m.Default() != mem || a.StorageManager() != m {
		t.Fatalf("WithStorage manager = %+v", m)
	}
	if a.Storage() != mem {
		t.Fatal("WithStorage store changed")
	}

	local, public := storage.Memory(), storage.Memory()
	disks := storage.NewManager("local", local)
	if err := disks.Register("public", public); err != nil {
		t.Fatal(err)
	}
	a = New(WithStorageManager(disks))
	if a.StorageManager() != disks || a.Storage() != local {
		t.Fatalf("WithStorageManager: manager %p storage %v", a.StorageManager(), a.Storage())
	}

	empty := storage.NewManager("", nil)
	if a := New(WithStorageManager(empty)); a.Storage() != storage.Store(empty) {
		t.Fatalf("manager without default: storage %v", a.Storage())
	}

	upload := storage.Memory()
	a = New(WithStorage(upload), WithStorageManager(disks))
	if a.Storage() != upload || a.StorageManager() != disks {
		t.Fatal("WithStorage and WithStorageManager together must keep both")
	}
}
