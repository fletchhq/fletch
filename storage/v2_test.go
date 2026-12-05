package storage_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/storagetest"
)

// plainStore hides every optional interface of the store it wraps, so the
// helpers take their fallback paths.
type plainStore struct{ s storage.Store }

func (p plainStore) Put(ctx context.Context, k string, r io.Reader) error { return p.s.Put(ctx, k, r) }
func (p plainStore) Open(ctx context.Context, k string) (io.ReadCloser, error) {
	return p.s.Open(ctx, k)
}
func (p plainStore) Stat(ctx context.Context, k string) (storage.ObjectInfo, error) {
	return p.s.Stat(ctx, k)
}
func (p plainStore) Delete(ctx context.Context, k string) error { return p.s.Delete(ctx, k) }
func (p plainStore) SignedURL(ctx context.Context, k string, d time.Duration) (string, error) {
	return p.s.SignedURL(ctx, k, d)
}
func (p plainStore) Describe() storage.Description { return storage.Description{Provider: "plain"} }

func newSigned(t *testing.T, inner storage.Store, now func() time.Time) *storage.SignedDisk {
	t.Helper()
	s, err := storage.NewSignedDisk(inner, storage.SignedConfig{Secret: []byte("0123456789abcdef0123456789abcdef"), BaseURL: "/_fletch/storage", Now: now})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMemoryExtended(t *testing.T) {
	storagetest.RunExtendedSuite(t, func(*testing.T) storage.Store { return storage.Memory() })
}

func TestDiskExtended(t *testing.T) {
	storagetest.RunExtendedSuite(t, func(t *testing.T) storage.Store {
		t.Helper()
		return storage.Disk(t.TempDir())
	})
}

func TestSignedDiskConformance(t *testing.T) {
	newStore := func(t *testing.T) storage.Store {
		t.Helper()
		return newSigned(t, storage.Disk(t.TempDir()), nil)
	}
	storagetest.Run(t, newStore)
	storagetest.RunExtendedSuite(t, newStore)
}

func TestManagerConformance(t *testing.T) {
	newStore := func(*testing.T) storage.Store { return storage.NewManager("local", storage.Memory()) }
	storagetest.Run(t, newStore)
	storagetest.RunExtendedSuite(t, newStore)
}

func TestFakeConformanceAndAssertions(t *testing.T) {
	storagetest.Run(t, func(*testing.T) storage.Store { return storagetest.Fake() })
	storagetest.RunExtendedSuite(t, func(*testing.T) storage.Store { return storagetest.Fake() })

	ctx := context.Background()
	f := storagetest.Fake()
	if _, err := f.PutWithOptions(ctx, "avatars/1.png", bytes.NewReader([]byte("\x89PNG\r\n\x1a\nxxxx")), storage.PutOptions{Metadata: map[string]string{"user": "7"}}); err != nil {
		t.Fatal(err)
	}
	f.AssertExists(t, "avatars/1.png")
	f.AssertMissing(t, "avatars/2.png")
	f.AssertSize(t, "avatars/1.png", 12)
	f.AssertContentType(t, "avatars/1.png", "image/png")
	f.AssertCount(t, "avatars/", 1)
	f.AssertMetadata(t, "avatars/1.png", "user", "7")

	probe := &recordingTB{TB: t}
	f.AssertExists(probe, "nope")
	f.AssertSize(probe, "avatars/1.png", 99)
	f.AssertContentType(probe, "avatars/1.png", "text/plain")
	f.AssertCount(probe, "avatars/", 3)
	f.AssertMetadata(probe, "avatars/1.png", "user", "8")
	f.AssertMissing(probe, "avatars/1.png")
	if probe.errors != 6 {
		t.Fatalf("failing assertions reported %d errors, want 6", probe.errors)
	}
}

type recordingTB struct {
	testing.TB
	errors int
}

func (r *recordingTB) Errorf(string, ...any) { r.errors++ }
func (r *recordingTB) Helper()               {}

func TestHelpersFallBackOnPlainStores(t *testing.T) {
	ctx := context.Background()
	s := plainStore{storage.Memory()}
	if caps := storage.Capabilities(s); len(caps) != 0 {
		t.Fatalf("plain caps = %v", caps)
	}
	m, err := storage.PutWithOptions(ctx, s, "a/doc.json", strings.NewReader(`{"a":1}`), storage.PutOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if m.SHA256 == "" || m.ContentType != "application/json" || m.Size != 7 {
		t.Fatalf("fallback put meta = %+v", m)
	}
	rc, meta, err := storage.OpenRange(ctx, s, "a/doc.json", 2, 3)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != `a":` || meta.Size != 7 {
		t.Fatalf("fallback range = %q %+v", b, meta)
	}
	if _, _, err := storage.OpenRange(ctx, s, "a/doc.json", 7, 0); !errors.Is(err, storage.ErrInvalidRange) {
		t.Fatalf("fallback past end = %v", err)
	}
	if err := storage.Copy(ctx, s, "a/doc.json", "b/doc.json"); err != nil {
		t.Fatal(err)
	}
	if err := storage.Move(ctx, s, "b/doc.json", "c/doc.json"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, "b/doc.json"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("move left source: %v", err)
	}
	if err := storage.DeleteMany(ctx, s, []string{"a/doc.json", "c/doc.json"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Stat(ctx, "a/doc.json"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatal("DeleteMany fallback kept a key")
	}
	if _, err := storage.List(ctx, s, "", storage.ListOptions{}); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatalf("List on plain store = %v", err)
	}
}

func TestCapabilities(t *testing.T) {
	all := []string{"list", "copy", "batch_delete", "range", "options", "meta"}
	if got := storage.Capabilities(storage.Memory()); !slices.Equal(got, all) {
		t.Fatalf("memory caps = %v", got)
	}
	signed := newSigned(t, storage.Memory(), nil)
	if got := storage.Capabilities(signed); !slices.Equal(got, append(all, "upload_signer")) {
		t.Fatalf("signed caps = %v", got)
	}
	m := storage.NewManager("", nil)
	if got := storage.Capabilities(m); len(got) != 0 {
		t.Fatalf("empty manager caps = %v", got)
	}
	if err := m.Register("plain", plainStore{storage.Memory()}); err != nil {
		t.Fatal(err)
	}
	if got := storage.Capabilities(m); len(got) != 0 {
		t.Fatalf("manager over plain caps = %v", got)
	}
}

func TestManager(t *testing.T) {
	ctx := context.Background()
	empty := storage.NewManager("", nil)
	if empty.Default() != nil || empty.DefaultName() != "" || len(empty.Names()) != 0 {
		t.Fatal("empty manager not empty")
	}
	if err := empty.Put(ctx, "k", strings.NewReader("x")); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatalf("Put without default = %v", err)
	}
	if _, err := empty.Open(ctx, "k"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Open without default = %v", err)
	}
	if _, err := empty.Stat(ctx, "k"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("Stat without default = %v", err)
	}
	if _, err := empty.StatMeta(ctx, "k"); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("StatMeta without default = %v", err)
	}
	if _, err := empty.SignedURL(ctx, "k", time.Minute); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatalf("SignedURL without default = %v", err)
	}
	if _, err := empty.PresignPut(ctx, "k", storage.UploadSignOptions{}); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatalf("PresignPut without default = %v", err)
	}

	local, public := storage.Memory(), newSigned(t, storage.Memory(), nil)
	m := storage.NewManager("local", local)
	if err := m.Register("public", public); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []struct {
		name string
		s    storage.Store
	}{{"", local}, {"local", local}, {"x", nil}, {"has space", local}, {"self", m}} {
		if err := m.Register(bad.name, bad.s); err == nil {
			t.Errorf("Register(%q) accepted", bad.name)
		}
	}
	if got := m.Names(); !slices.Equal(got, []string{"local", "public"}) {
		t.Fatalf("names = %v", got)
	}
	if d, err := m.Disk("public"); err != nil || d != public {
		t.Fatalf("Disk(public) = %v %v", d, err)
	}
	if d, err := m.Disk(""); err != nil || d != local {
		t.Fatalf("Disk(\"\") = %v %v", d, err)
	}
	if _, err := m.Disk("nope"); !errors.Is(err, storage.ErrUnknownDisk) {
		t.Fatalf("Disk(nope) = %v", err)
	}
	func() {
		defer func() {
			if recover() == nil {
				t.Error("MustDisk(nope) did not panic")
			}
		}()
		m.MustDisk("nope")
	}()
	if err := m.Put(ctx, "k", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := local.Stat(ctx, "k"); err != nil {
		t.Fatal("manager Put did not reach the default disk")
	}
	if _, err := m.PresignPut(ctx, "k", storage.UploadSignOptions{}); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatalf("PresignPut on memory default = %v", err)
	}
	if err := m.SetDefault("nope"); !errors.Is(err, storage.ErrUnknownDisk) {
		t.Fatalf("SetDefault(nope) = %v", err)
	}
	if err := m.SetDefault("public"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.PresignPut(ctx, "k", storage.UploadSignOptions{}); err != nil {
		t.Fatalf("PresignPut on signed default = %v", err)
	}
	d := m.DescribeManager()
	if d.Default != "public" || len(d.Disks) != 2 || d.Disks[0].Name != "local" || !d.Disks[1].Default {
		t.Fatalf("describe = %+v", d)
	}
	if !slices.Contains(d.Disks[1].Capabilities, "upload_signer") || d.Disks[1].Description.Settings["secret"] != storage.Redacted {
		t.Fatalf("public disk description = %+v", d.Disks[1])
	}
	if desc := m.Describe(); desc.Provider != "storage.manager" || desc.Settings["default"] != "public" || desc.Settings["disks"] != "local,public" {
		t.Fatalf("Describe = %+v", desc)
	}

	first := storage.NewManager("", nil)
	if err := first.Register("only", local); err != nil || first.DefaultName() != "only" {
		t.Fatalf("first registered disk is not default: %q %v", first.DefaultName(), err)
	}
}

func TestDiskSidecars(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := storage.Disk(root)
	if _, err := storage.PutWithOptions(ctx, s, "docs/a.txt", strings.NewReader("hello"), storage.PutOptions{Metadata: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("docs/a.txt"))
	h := hex.EncodeToString(sum[:])
	if _, err := os.Stat(filepath.Join(root, ".fletch-meta", h[:2], h+".json")); err != nil {
		t.Fatalf("sidecar missing: %v", err)
	}
	for _, key := range []string{".fletch-meta/docs/a.txt.json", ".fletch-meta/x"} {
		if err := s.Put(ctx, key, strings.NewReader("evil")); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Put(%q) = %v", key, err)
		}
		if _, err := s.Open(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Open(%q) = %v", key, err)
		}
		if err := s.Delete(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Delete(%q) = %v", key, err)
		}
	}
	if _, err := storage.List(ctx, s, ".fletch-meta/", storage.ListOptions{}); !errors.Is(err, storage.ErrInvalidKey) {
		t.Errorf("List(.fletch-meta/) = %v", err)
	}
	page, err := storage.List(ctx, s, "", storage.ListOptions{Delimiter: "/"})
	if err != nil || len(page.Objects) != 0 || !slices.Equal(page.Prefixes, []string{"docs/"}) {
		t.Fatalf("root listing shows sidecars: %+v %v", page, err)
	}

	// A file changed behind the store's back is re-read, not trusted.
	if err := os.WriteFile(filepath.Join(root, "docs", "a.txt"), []byte("changed!"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err := storage.StatMeta(ctx, s, "docs/a.txt")
	if err != nil || m.Size != 8 || m.Metadata != nil || m.SHA256 == "" {
		t.Fatalf("stale sidecar trusted: %+v %v", m, err)
	}

	// A file written before sidecars existed gets one on first StatMeta.
	if err := os.WriteFile(filepath.Join(root, "legacy.png"), []byte("\x89PNG\r\n\x1a\nzz"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, err = storage.StatMeta(ctx, s, "legacy.png")
	if err != nil || m.ContentType != "image/png" || m.ETag == "" {
		t.Fatalf("legacy meta = %+v %v", m, err)
	}
	lsum := sha256.Sum256([]byte("legacy.png"))
	lh := hex.EncodeToString(lsum[:])
	if _, err := os.Stat(filepath.Join(root, ".fletch-meta", lh[:2], lh+".json")); err != nil {
		t.Fatalf("legacy sidecar not backfilled: %v", err)
	}

	if err := s.Delete(ctx, "docs/a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".fletch-meta", h[:2], h+".json")); !os.IsNotExist(err) {
		t.Fatalf("sidecar survived Delete: %v", err)
	}
	if err := s.Put(ctx, "x/.put-0011223344556677", strings.NewReader("y")); err != nil {
		t.Fatal(err)
	}
	if page, _ := storage.List(ctx, s, "x/", storage.ListOptions{}); len(page.Objects) != 0 {
		t.Fatalf("temp-named file listed: %+v", page)
	}
}

func TestListRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	for _, s := range []storage.Store{storage.Memory(), storage.Disk(t.TempDir())} {
		for _, p := range []string{"/abs", "../x", "a/../b", `a\b`, "a//b"} {
			if _, err := storage.List(ctx, s, p, storage.ListOptions{}); !errors.Is(err, storage.ErrInvalidKey) {
				t.Errorf("%s List(%q) = %v", s.Describe().Provider, p, err)
			}
		}
		if _, err := storage.List(ctx, s, "", storage.ListOptions{Cursor: "!!!"}); err == nil {
			t.Errorf("%s accepted a bad cursor", s.Describe().Provider)
		}
	}
}

func TestServeObject(t *testing.T) {
	ctx := context.Background()
	s := storage.Memory()
	if _, err := storage.PutWithOptions(ctx, s, "f/digits.txt", strings.NewReader("0123456789"), storage.PutOptions{
		ContentType: "text/plain", CacheControl: "public, max-age=60", ContentDisposition: `attachment; filename="d.txt"`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "f/page.html", strings.NewReader("<html><script>alert(1)</script>")); err != nil {
		t.Fatal(err)
	}
	do := func(method, key string, hdr map[string]string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/x", nil)
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		storage.ServeObject(w, r, s, key)
		return w
	}
	w := do("GET", "f/digits.txt", nil)
	etag := w.Header().Get("ETag")
	if w.Code != 200 || w.Body.String() != "0123456789" || etag == "" {
		t.Fatalf("GET = %d %q etag %q", w.Code, w.Body, etag)
	}
	for k, v := range map[string]string{"Content-Type": "text/plain", "Cache-Control": "public, max-age=60", "Content-Disposition": `attachment; filename="d.txt"`, "Accept-Ranges": "bytes", "X-Content-Type-Options": "nosniff"} {
		if got := w.Header().Get(k); got != v {
			t.Errorf("%s = %q want %q", k, got, v)
		}
	}
	if w := do("GET", "f/digits.txt", map[string]string{"Range": "bytes=2-4"}); w.Code != 206 || w.Body.String() != "234" || w.Header().Get("Content-Range") != "bytes 2-4/10" {
		t.Errorf("range = %d %q %q", w.Code, w.Body, w.Header().Get("Content-Range"))
	}
	if w := do("GET", "f/digits.txt", map[string]string{"Range": "bytes=-3"}); w.Code != 206 || w.Body.String() != "789" {
		t.Errorf("suffix range = %d %q", w.Code, w.Body)
	}
	if w := do("GET", "f/digits.txt", map[string]string{"Range": "bytes=50-60"}); w.Code != 416 {
		t.Errorf("unsatisfiable = %d", w.Code)
	}
	if w := do("GET", "f/digits.txt", map[string]string{"If-None-Match": etag}); w.Code != 304 || w.Body.Len() != 0 {
		t.Errorf("If-None-Match = %d", w.Code)
	}
	if w := do("HEAD", "f/digits.txt", nil); w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "10" {
		t.Errorf("HEAD = %d %q len %q", w.Code, w.Body, w.Header().Get("Content-Length"))
	}
	if w := do("GET", "f/missing", nil); w.Code != 404 {
		t.Errorf("missing = %d", w.Code)
	}
	if w := do("POST", "f/digits.txt", nil); w.Code != 405 {
		t.Errorf("POST = %d", w.Code)
	}
	if w := do("GET", "f/page.html", nil); !strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("html served without sandbox CSP: %v", w.Header())
	}
	if w := do("GET", "f/digits.txt", nil); w.Header().Get("Content-Security-Policy") != "" {
		t.Errorf("plain text got a CSP")
	}
}

func TestNewSignedDiskValidation(t *testing.T) {
	cases := []storage.SignedConfig{
		{BaseURL: "/s"},
		{Secret: []byte("k")},
		{Secret: []byte("k"), BaseURL: "relative/path"},
		{Secret: []byte("k"), BaseURL: "/s?x=1"},
		{Secret: []byte("k"), BaseURL: "https:///nohost"},
	}
	for _, c := range cases {
		if _, err := storage.NewSignedDisk(storage.Memory(), c); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
	if _, err := storage.NewSignedDisk(nil, storage.SignedConfig{Secret: []byte("k"), BaseURL: "/s"}); err == nil {
		t.Error("accepted nil inner")
	}
	s, err := storage.NewSignedDisk(storage.Memory(), storage.SignedConfig{Secret: []byte("super-secret-value"), BaseURL: "https://app.test/_fletch/storage/"})
	if err != nil {
		t.Fatal(err)
	}
	d := s.Describe()
	if d.Settings["secret"] != storage.Redacted || d.Settings["default_ttl"] != "15m0s" || d.Settings["inner_provider"] != "storage.memory" {
		t.Fatalf("describe = %+v", d)
	}
	for _, v := range d.Settings {
		if strings.Contains(v, "super-secret") {
			t.Fatal("secret leaked")
		}
	}
	u, _ := s.SignedURL(context.Background(), "a b/c.txt", 0)
	if !strings.HasPrefix(u, "https://app.test/_fletch/storage/a%20b/c.txt?") {
		t.Fatalf("url = %q", u)
	}
}

func TestSignedDiskDownloads(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_800_000_000, 0)
	clock := func() time.Time { return now }
	s := newSigned(t, storage.Disk(t.TempDir()), clock)
	if err := s.Put(ctx, "docs/hello world.txt", strings.NewReader("hello signed")); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/_fletch/storage/", s.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	u, err := s.SignedURL(ctx, "docs/hello world.txt", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	get := func(raw string, hdr map[string]string) (*http.Response, string) {
		req, _ := http.NewRequest("GET", srv.URL+raw, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	if resp, body := get(u, nil); resp.StatusCode != 200 || body != "hello signed" {
		t.Fatalf("download = %d %q", resp.StatusCode, body)
	}
	if resp, body := get(u, map[string]string{"Range": "bytes=6-"}); resp.StatusCode != 206 || body != "signed" {
		t.Fatalf("range download = %d %q", resp.StatusCode, body)
	}

	parsed, _ := url.Parse(u)
	q := parsed.Query()
	tampered := []string{
		strings.Replace(u, "hello%20world", "hello%20worle", 1),
		strings.Replace(u, "exp="+q.Get("exp"), "exp=9999999999", 1),
		strings.Replace(u, "sig="+q.Get("sig"), "sig="+strings.Repeat("0", 64), 1),
		strings.Replace(u, "sig="+q.Get("sig"), "sig=nothex", 1),
		parsed.Path,
	}
	for _, bad := range tampered {
		if resp, _ := get(bad, nil); resp.StatusCode != 403 {
			t.Errorf("tampered %q = %d", bad, resp.StatusCode)
		}
	}
	now = now.Add(2 * time.Minute)
	if resp, _ := get(u, nil); resp.StatusCode != 403 {
		t.Errorf("expired = %d", resp.StatusCode)
	}
	if resp, _ := get("/_fletch/storage/../../etc/passwd?exp=1&sig=00", nil); resp.StatusCode == 200 {
		t.Error("traversal served")
	}
}

// pngSig is the 8-byte PNG signature, the shortest body that sniffs as
// image/png.
const pngSig = "\x89PNG\r\n\x1a\n"

func TestSignedDiskPut(t *testing.T) {
	ctx := context.Background()
	inner := storage.Disk(t.TempDir())
	s := newSigned(t, inner, nil)
	srv := httptest.NewServer(http.StripPrefix("/_fletch/storage", s.Handler()))
	defer srv.Close()

	up, err := s.PresignPut(ctx, "uploads/a.png", storage.UploadSignOptions{ContentType: "image/png", MinSize: 4, MaxSize: 16})
	if err != nil {
		t.Fatal(err)
	}
	if up.Method != "PUT" || up.Headers["Content-Type"] != "image/png" || up.Expires.IsZero() {
		t.Fatalf("presigned = %+v", up)
	}
	put := func(raw, ct string, body io.Reader) int {
		req, _ := http.NewRequest("PUT", srv.URL+raw, body)
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := put(up.URL, "image/png", strings.NewReader(pngSig)); code != 201 {
		t.Fatalf("PUT = %d", code)
	}
	m, err := storage.StatMeta(ctx, inner, "uploads/a.png")
	if err != nil || m.Size != 8 || m.ContentType != "image/png" {
		t.Fatalf("stored = %+v %v", m, err)
	}
	if code := put(up.URL, "text/html", strings.NewReader(pngSig)); code != 415 {
		t.Errorf("wrong type = %d", code)
	}
	if code := put(up.URL, "image/png", strings.NewReader("12")); code != 400 {
		t.Errorf("too small = %d", code)
	}
	if code := put(up.URL, "image/png", strings.NewReader(strings.Repeat("x", 17))); code != 413 {
		t.Errorf("too large = %d", code)
	}
	// No Content-Length: the stream itself must be cut off.
	if code := put(up.URL, "image/png", io.MultiReader(strings.NewReader(strings.Repeat("y", 10)), strings.NewReader(strings.Repeat("y", 1<<20)))); code != 413 {
		t.Errorf("streamed too large = %d", code)
	}
	rc, _ := inner.Open(ctx, "uploads/a.png")
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != pngSig {
		t.Fatalf("rejected uploads changed the object: %q", b)
	}
	if code := put(strings.Replace(up.URL, "max=16", "max=1000000", 1), "image/png", strings.NewReader(pngSig)); code != 403 {
		t.Errorf("raised max = %d", code)
	}
	if code := put(strings.Replace(up.URL, "uploads/a.png", "uploads/b.png", 1), "image/png", strings.NewReader(pngSig)); code != 403 {
		t.Errorf("other key = %d", code)
	}
	if _, err := s.PresignPut(ctx, "k", storage.UploadSignOptions{SSEKMSKeyID: "kms"}); !errors.Is(err, storage.ErrUnsupported) {
		t.Errorf("KMS = %v", err)
	}
	if _, err := s.PresignPut(ctx, "k", storage.UploadSignOptions{MinSize: 5, MaxSize: 2}); err == nil {
		t.Error("inverted size range accepted")
	}
	if _, err := s.PresignPut(ctx, "../k", storage.UploadSignOptions{}); !errors.Is(err, storage.ErrInvalidKey) {
		t.Errorf("bad key = %v", err)
	}
	dl := httptest.NewServer(s.DownloadHandler())
	defer dl.Close()
	req, _ := http.NewRequest("PUT", dl.URL+"/uploads/a.png", strings.NewReader("x"))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 405 {
		t.Errorf("DownloadHandler accepted PUT: %v %v", resp.StatusCode, err)
	}
}

func postForm(t *testing.T, target string, fields map[string]string, fileBody io.Reader) int {
	t.Helper()
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		for _, k := range []string{"key", "expires", "Content-Type", "min-size", "max-size", "signature"} {
			if v, ok := fields[k]; ok {
				_ = mw.WriteField(k, v)
			}
		}
		fw, _ := mw.CreateFormFile("file", "f.bin")
		_, _ = io.Copy(fw, fileBody)
		mw.Close()
		pw.Close()
	}()
	resp, err := http.Post(target, mw.FormDataContentType(), pr)
	if err != nil {
		return 0
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func TestSignedDiskPost(t *testing.T) {
	ctx := context.Background()
	inner := storage.Memory()
	s := newSigned(t, inner, nil)
	mux := http.NewServeMux()
	mux.Handle("/_fletch/storage/", s.Handler())
	srv := httptest.NewServer(mux)
	defer srv.Close()

	post, err := s.PresignPost(ctx, "forms/doc.pdf", storage.UploadSignOptions{ContentType: "application/pdf", MaxSize: 32})
	if err != nil {
		t.Fatal(err)
	}
	if post.URL != "/_fletch/storage/" || post.Fields["key"] != "forms/doc.pdf" {
		t.Fatalf("post = %+v", post)
	}
	if code := postForm(t, srv.URL+post.URL, post.Fields, strings.NewReader("%PDF-1.7")); code != 201 {
		t.Fatalf("POST = %d", code)
	}
	m, err := storage.StatMeta(ctx, inner, "forms/doc.pdf")
	if err != nil || m.ContentType != "application/pdf" || m.Size != 8 {
		t.Fatalf("stored = %+v %v", m, err)
	}
	if code := postForm(t, srv.URL+post.URL, post.Fields, strings.NewReader(strings.Repeat("z", 4<<20))); code != 413 {
		t.Errorf("oversize POST = %d", code)
	}
	for field, v := range map[string]string{"key": "forms/other.pdf", "max-size": "999999", "Content-Type": "text/html", "expires": "9999999999"} {
		bad := map[string]string{}
		for k, x := range post.Fields {
			bad[k] = x
		}
		bad[field] = v
		if code := postForm(t, srv.URL+post.URL, bad, strings.NewReader("%PDF")); code != 403 {
			t.Errorf("tampered %s = %d", field, code)
		}
	}
	noSig := map[string]string{"key": "forms/x"}
	if code := postForm(t, srv.URL+post.URL, noSig, strings.NewReader("x")); code != 403 {
		t.Errorf("unsigned = %d", code)
	}
	if code := postForm(t, srv.URL+"/_fletch/storage/forms/doc.pdf", post.Fields, strings.NewReader("x")); code != 404 {
		t.Errorf("POST to object path = %d", code)
	}
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	go func() {
		for i := range 40 {
			_ = mw.WriteField(fmt.Sprintf("f%d", i), "v")
		}
		mw.Close()
		pw.Close()
	}()
	resp, err := http.Post(srv.URL+post.URL, mw.FormDataContentType(), pr)
	if err != nil || resp.StatusCode != 400 {
		t.Errorf("40 fields = %v %v", resp.StatusCode, err)
	}
	if c := storage.Capabilities(s); !slices.Contains(c, "upload_signer") {
		t.Fatalf("caps = %v", c)
	}
}
