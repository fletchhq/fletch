package fletch

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/storage"
)

func TestInspectReportsStorageDisks(t *testing.T) {
	signed, err := storage.NewSignedDisk(storage.Disk(t.TempDir()), storage.SignedConfig{Secret: []byte("TOPSECRETKEY-0123456789"), BaseURL: "/_fletch/storage"})
	if err != nil {
		t.Fatal(err)
	}
	m := storage.NewManager("local", signed)
	if err := m.Register("scratch", storage.Memory()); err != nil {
		t.Fatal(err)
	}
	a := New(WithStorageManager(m))

	si := a.Inspect().Subsystems["storage"]
	if si.Default != "local" || len(si.Disks) != 2 || si.Provider != "storage.signed" {
		t.Fatalf("storage = %+v", si)
	}
	local := si.Disks[0]
	if local.Name != "local" || !local.Default || local.Provider != "storage.signed" || local.Settings["secret"] != storage.Redacted || !slices.Contains(local.Capabilities, "upload_signer") {
		t.Fatalf("local = %+v", local)
	}
	if s := si.Disks[1]; s.Name != "scratch" || s.Default || slices.Contains(s.Capabilities, "upload_signer") {
		t.Fatalf("scratch = %+v", s)
	}

	var buf bytes.Buffer
	if !a.HandleInspectFlag([]string{"--fletch-inspect", "storage"}, &buf) {
		t.Fatal("flag not handled")
	}
	var sec ax.StorageInspect
	if err := json.Unmarshal(buf.Bytes(), &sec); err != nil {
		t.Fatal(err)
	}
	if sec.Source != "app" || sec.Default != "local" || len(sec.Disks) != 2 || strings.Contains(buf.String(), "TOPSECRETKEY") {
		t.Fatalf("section = %s", buf.String())
	}
}

func TestInspectStorageWithoutManagerHasOneDisk(t *testing.T) {
	si := New(WithStorage(storage.Memory())).Inspect().Subsystems["storage"]
	if si.Default != "default" || len(si.Disks) != 1 || si.Disks[0].Provider != "storage.memory" {
		t.Fatalf("storage = %+v", si)
	}
	si = New().Inspect().Subsystems["storage"]
	if len(si.Disks) != 1 || si.Provider != "storage.disk" {
		t.Fatalf("default storage = %+v", si)
	}
}
