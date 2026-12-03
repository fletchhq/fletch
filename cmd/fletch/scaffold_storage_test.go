package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scaffoldStorageMountsTest runs inside a scaffolded app's bootstrap
// package, where newDisks and mount are visible.
const scaffoldStorageMountsTest = `package bootstrap

import (
	"strings"
	"testing"

	fconfig "github.com/fletchhq/fletch/config"

	"example.com/demo/config"
)

func signedDisk(root, url string) config.DiskConfig {
	return config.DiskConfig{Driver: "local", Root: root, URL: url, SigningSecret: fconfig.NewSecret("0123456789abcdef0123456789abcdef")}
}

func TestSignedDisksGetDistinctMounts(t *testing.T) {
	var cfg config.Config
	cfg.Storage.Default = "local"
	cfg.Storage.Disks = map[string]config.DiskConfig{
		"local":   signedDisk(t.TempDir(), ""),
		"avatars": signedDisk(t.TempDir(), ""),
		"reports": signedDisk(t.TempDir(), ""),
	}
	d, err := newDisks(cfg)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"local": "/_fletch/storage", "avatars": "/_fletch/storage/avatars", "reports": "/_fletch/storage/reports"}
	for name, path := range want {
		if got := d.signed[name].Describe().Settings["base_url"]; got != path {
			t.Errorf("%s mounts at %q, want %q", name, got, path)
		}
	}
}

func TestDuplicateSignedMountsFail(t *testing.T) {
	for name, disks := range map[string]map[string]config.DiskConfig{
		"same url":         {"a": signedDisk(t.TempDir(), "/files"), "b": signedDisk(t.TempDir(), "/files/")},
		"url hits default": {"local": signedDisk(t.TempDir(), ""), "b": signedDisk(t.TempDir(), "/_fletch/storage")},
		"absolute url":     {"a": signedDisk(t.TempDir(), "https://cdn.test/files"), "b": signedDisk(t.TempDir(), "/files")},
	} {
		var cfg config.Config
		cfg.Storage.Disks = disks
		if _, err := newDisks(cfg); err == nil || !strings.Contains(err.Error(), "both mount at") {
			t.Errorf("%s: newDisks = %v, want a duplicate mount error", name, err)
		}
	}
}
`

func TestScaffoldSignedDiskMounts(t *testing.T) {
	root := scaffoldRoot(t)
	dir := filepath.Join(t.TempDir(), "demo")
	if out, errOut, code := runCLI(t, "new", "demo", "--dir", dir, "--module", "example.com/demo", "--fletch-path", root); code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if err := os.WriteFile(filepath.Join(dir, "bootstrap", "storage_mounts_test.go"), []byte(scaffoldStorageMountsTest), 0o644); err != nil {
		t.Fatal(err)
	}
	out := goIn(t, dir, "test", "-count=1", "-run", "TestSignedDisksGetDistinctMounts|TestDuplicateSignedMountsFail", "-v", "./bootstrap")
	for _, want := range []string{"--- PASS: TestSignedDisksGetDistinctMounts", "--- PASS: TestDuplicateSignedMountsFail"} {
		if !strings.Contains(out, want) {
			t.Fatalf("scaffold mount tests did not pass (%q):\n%s", want, out)
		}
	}
}

func TestSignedPathForMatchesScaffold(t *testing.T) {
	for _, c := range []struct{ name, def, want string }{
		{"local", "local", "/_fletch/storage"},
		{"avatars", "local", "/_fletch/storage/avatars"},
		{"public", "public", "/_fletch/storage"},
	} {
		if got := signedPathFor(c.name, c.def); got != c.want {
			t.Errorf("signedPathFor(%q, %q) = %q, want %q", c.name, c.def, got, c.want)
		}
	}
}
