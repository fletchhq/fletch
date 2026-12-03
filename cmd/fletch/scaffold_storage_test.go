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
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch"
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
	want := map[string]string{"local": "/_fletch/storage/local", "avatars": "/_fletch/storage/avatars", "reports": "/_fletch/storage/reports"}
	for name, path := range want {
		if got := d.signed[name].Describe().Settings["base_url"]; got != path {
			t.Errorf("%s mounts at %q, want %q", name, got, path)
		}
	}
}

func TestSignedDisksDispatchWithoutShadowing(t *testing.T) {
	var cfg config.Config
	cfg.Storage.Default = "local"
	cfg.Storage.Disks = map[string]config.DiskConfig{
		"local":   signedDisk(t.TempDir(), ""),
		"avatars": signedDisk(t.TempDir(), ""),
	}
	d, err := newDisks(cfg)
	if err != nil {
		t.Fatal(err)
	}
	app := fletch.New()
	d.mount(app)
	srv := httptest.NewServer(app.Handler())
	defer srv.Close()
	ctx := context.Background()
	for _, c := range []struct{ disk, key, body string }{
		{"local", "avatars/photo.png", "default disk bytes"},
		{"avatars", "photo.png", "avatars disk bytes"},
	} {
		disk := d.MustDisk(c.disk)
		if err := disk.Put(ctx, c.key, strings.NewReader(c.body)); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ disk, key, body string }{
		{"local", "avatars/photo.png", "default disk bytes"},
		{"avatars", "photo.png", "avatars disk bytes"},
	} {
		u, err := d.MustDisk(c.disk).SignedURL(ctx, c.key, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.Get(srv.URL + u)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(b) != c.body {
			t.Errorf("%s %s via %s = %d %q, want %q", c.disk, c.key, u, resp.StatusCode, b, c.body)
		}
	}
}

func TestOverlappingSignedMountsFail(t *testing.T) {
	for name, disks := range map[string]map[string]config.DiskConfig{
		"same url":         {"a": signedDisk(t.TempDir(), "/files"), "b": signedDisk(t.TempDir(), "/files/")},
		"url hits default": {"local": signedDisk(t.TempDir(), ""), "b": signedDisk(t.TempDir(), "/_fletch/storage/local")},
		"absolute url":     {"a": signedDisk(t.TempDir(), "https://cdn.test/files"), "b": signedDisk(t.TempDir(), "/files")},
		"nested":           {"a": signedDisk(t.TempDir(), "/files"), "b": signedDisk(t.TempDir(), "/files/b")},
		"parent of auto":   {"local": signedDisk(t.TempDir(), ""), "b": signedDisk(t.TempDir(), "/_fletch")},
	} {
		var cfg config.Config
		cfg.Storage.Disks = disks
		if _, err := newDisks(cfg); err == nil || !strings.Contains(err.Error(), "overlapping mounts") {
			t.Errorf("%s: newDisks = %v, want an overlapping mount error", name, err)
		}
	}
	var cfg config.Config
	cfg.Storage.Disks = map[string]config.DiskConfig{"a": signedDisk(t.TempDir(), "/files"), "b": signedDisk(t.TempDir(), "/files-b")}
	if _, err := newDisks(cfg); err != nil {
		t.Errorf("sibling prefixes rejected: %v", err)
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
	out := goIn(t, dir, "test", "-count=1", "-run", "TestSignedDisksGetDistinctMounts|TestSignedDisksDispatchWithoutShadowing|TestOverlappingSignedMountsFail", "-v", "./bootstrap")
	for _, want := range []string{"--- PASS: TestSignedDisksGetDistinctMounts", "--- PASS: TestSignedDisksDispatchWithoutShadowing", "--- PASS: TestOverlappingSignedMountsFail"} {
		if !strings.Contains(out, want) {
			t.Fatalf("scaffold mount tests did not pass (%q):\n%s", want, out)
		}
	}
}

func TestSignedPathForMatchesScaffold(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		{"local", "/_fletch/storage/local"},
		{"avatars", "/_fletch/storage/avatars"},
		{"public", "/_fletch/storage/public"},
	} {
		if got := signedPathFor(c.name); got != c.want {
			t.Errorf("signedPathFor(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}
