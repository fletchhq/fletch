package storage_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/storage"
)

func TestDiskRejectsReservedKeys(t *testing.T) {
	ctx := context.Background()
	s := storage.Disk(t.TempDir())
	if err := s.Put(ctx, "ok.txt", strings.NewReader("ok")); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{".FLETCH-META/x", ".Fletch-Meta/ab/cd.json", ".fletch-tmp-0123456789abcdef", "a/.fletch-tmp-x", ".FLETCH-TMP-x", "a/.Fletch-Tmp-y"} {
		if err := s.Put(ctx, key, strings.NewReader("evil")); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Put(%q) = %v", key, err)
		}
		if _, err := storage.PutWithOptions(ctx, s, key, strings.NewReader("evil"), storage.PutOptions{}); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("PutWithOptions(%q) = %v", key, err)
		}
		if _, err := s.Open(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Open(%q) = %v", key, err)
		}
		if _, _, err := storage.OpenRange(ctx, s, key, 0, 1); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("OpenRange(%q) = %v", key, err)
		}
		if _, err := s.Stat(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Stat(%q) = %v", key, err)
		}
		if _, err := storage.StatMeta(ctx, s, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("StatMeta(%q) = %v", key, err)
		}
		if err := s.Delete(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Delete(%q) = %v", key, err)
		}
		if err := storage.Copy(ctx, s, "ok.txt", key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Copy(to %q) = %v", key, err)
		}
		if err := storage.Copy(ctx, s, key, "copy.txt"); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Copy(from %q) = %v", key, err)
		}
	}
	if _, err := storage.List(ctx, s, ".FLETCH-META/", storage.ListOptions{}); !errors.Is(err, storage.ErrInvalidKey) {
		t.Errorf("List(.FLETCH-META/) = %v", err)
	}
}

func sidecarFile(root, key string) string {
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(root, ".fletch-meta", h[:2], h+".json")
}

func TestDiskRejectsSymlinkIntoMeta(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := storage.Disk(root)
	if err := s.Put(ctx, "a.txt", strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	side := sidecarFile(root, "a.txt")
	if err := os.Symlink(filepath.Join(root, ".fletch-meta"), filepath.Join(root, "link")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := os.Symlink(side, filepath.Join(root, "side")); err != nil {
		t.Fatal(err)
	}
	rel, _ := filepath.Rel(filepath.Join(root, ".fletch-meta"), side)
	viaDir := "link/" + filepath.ToSlash(rel)
	for _, key := range []string{viaDir, "side"} {
		if _, err := s.Open(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Open(%q) = %v", key, err)
		}
		if _, err := s.Stat(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Stat(%q) = %v", key, err)
		}
		if _, err := storage.StatMeta(ctx, s, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("StatMeta(%q) = %v", key, err)
		}
		if _, _, err := storage.OpenRange(ctx, s, key, 0, 1); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("OpenRange(%q) = %v", key, err)
		}
		if err := s.Delete(ctx, key); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("Delete(%q) = %v", key, err)
		}
	}
	if err := s.Put(ctx, viaDir, strings.NewReader(`{"size":1}`)); !errors.Is(err, storage.ErrInvalidKey) {
		t.Errorf("Put through link = %v", err)
	}
	if err := s.Put(ctx, "link/planted.json", strings.NewReader("x")); !errors.Is(err, storage.ErrInvalidKey) {
		t.Errorf("Put new file through link = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, ".fletch-meta", "planted.json")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("file planted in .fletch-meta: %v", err)
	}
	if _, err := os.Stat(side); err != nil {
		t.Errorf("sidecar removed through link: %v", err)
	}
	m, err := storage.StatMeta(ctx, s, "a.txt")
	if err != nil || m.Size != 5 || m.SHA256 == "" {
		t.Fatalf("a.txt = %+v %v", m, err)
	}
}

func TestDiskSidecarsDoNotCollide(t *testing.T) {
	ctx := context.Background()
	s := storage.Disk(t.TempDir())
	if _, err := storage.PutWithOptions(ctx, s, "a", strings.NewReader("one"), storage.PutOptions{ContentType: "text/one", Metadata: map[string]string{"who": "a"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := storage.PutWithOptions(ctx, s, "a.json/b", strings.NewReader("two!"), storage.PutOptions{ContentType: "text/two", Metadata: map[string]string{"who": "b"}}); err != nil {
		t.Fatalf("a.json/b after a: %v", err)
	}
	for key, want := range map[string][2]string{"a": {"text/one", "a"}, "a.json/b": {"text/two", "b"}} {
		m, err := storage.StatMeta(ctx, s, key)
		if err != nil || m.ContentType != want[0] || m.Metadata["who"] != want[1] {
			t.Errorf("StatMeta(%q) = %+v %v", key, m, err)
		}
	}
}

func TestDiskDeleteChildOfFile(t *testing.T) {
	ctx := context.Background()
	s := storage.Disk(t.TempDir())
	if err := s.Put(ctx, "file", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "file/child"); err != nil {
		t.Fatalf("Delete(file/child) = %v", err)
	}
	if err := storage.DeleteMany(ctx, s, []string{"file/child", "missing/x"}); err != nil {
		t.Fatalf("DeleteMany = %v", err)
	}
}

func TestDiskFailedCommitLeavesNoSidecar(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := storage.Disk(root)
	if err := s.Put(ctx, "d/x", strings.NewReader("x")); err != nil {
		t.Fatal(err)
	}
	if err := s.Put(ctx, "d", strings.NewReader("over a directory")); err == nil {
		t.Fatal("Put over a directory succeeded")
	}
	if _, err := os.Stat(sidecarFile(root, "d")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("sidecar left for a failed Put: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "d"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".fletch-tmp-") {
			t.Fatalf("temp file left: %s", e.Name())
		}
	}
}

type failingReader struct{ n int }

func (r *failingReader) Read(p []byte) (int, error) {
	if r.n <= 0 {
		return 0, errors.New("boom")
	}
	n := min(len(p), r.n)
	for i := range p[:n] {
		p[i] = 'x'
	}
	r.n -= n
	return n, nil
}

func TestDiskFailedUploadRemovesTemp(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := storage.Disk(root)
	if err := s.Put(ctx, "x.bin", &failingReader{n: 64 << 10}); err == nil {
		t.Fatal("Put with a failing reader succeeded")
	}
	if _, err := storage.PutWithOptions(ctx, s, "y.bin", &failingReader{n: 64 << 10}, storage.PutOptions{}); err == nil {
		t.Fatal("PutWithOptions with a failing reader succeeded")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".fletch-tmp-") {
			t.Fatalf("temp file left after a failed upload: %s", e.Name())
		}
	}
}

const testSecret = "0123456789abcdef0123456789abcdef"

func TestSignedDiskConfigHardening(t *testing.T) {
	if _, err := storage.NewSignedDisk(storage.Memory(), storage.SignedConfig{Secret: []byte("fifteen-bytes!!"), BaseURL: "/s"}); err == nil {
		t.Error("accepted a 15-byte secret")
	}
	if _, err := storage.NewSignedDisk(storage.Memory(), storage.SignedConfig{Secret: []byte("sixteen-bytes!!!"), BaseURL: "/s"}); err != nil {
		t.Errorf("rejected a 16-byte secret: %v", err)
	}
	for _, base := range []string{
		"https://user:pass@app.test/s", "http://user@app.test/s", "ftp://app.test/s", "javascript:alert(1)",
		"//evil.test/s", "relative/path", "/s?x=1", "/s#frag", "https:///nohost", `/s\x`,
	} {
		if _, err := storage.NewSignedDisk(storage.Memory(), storage.SignedConfig{Secret: []byte(testSecret), BaseURL: base}); err == nil {
			t.Errorf("accepted BaseURL %q", base)
		}
	}
	for _, base := range []string{"/s", "/_fletch/storage/", "http://app.test/s", "https://app.test:8443/s"} {
		if _, err := storage.NewSignedDisk(storage.Memory(), storage.SignedConfig{Secret: []byte(testSecret), BaseURL: base}); err != nil {
			t.Errorf("rejected BaseURL %q: %v", base, err)
		}
	}
}

func TestSignedDiskBaseURLErrorHidesCredentials(t *testing.T) {
	for _, base := range []string{"https://admin:hunter2-secret@app.test/s", "http://tok3n-secret@app.test/s", "https://u:hunter2-secret@app.test/s?x=1", "https://u:hunter2-secret@[bad/s"} {
		_, err := storage.NewSignedDisk(storage.Memory(), storage.SignedConfig{Secret: []byte(testSecret), BaseURL: base})
		if err == nil {
			t.Fatalf("accepted BaseURL %q", base)
		}
		for _, leak := range []string{"hunter2", "tok3n", "admin", "app.test"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("error %q leaks %q", err, leak)
			}
		}
	}
}

func TestSignedDiskSignaturesAreBoundToMount(t *testing.T) {
	ctx := context.Background()
	inner := storage.Memory()
	if err := inner.Put(ctx, "doc.txt", strings.NewReader("private")); err != nil {
		t.Fatal(err)
	}
	a, err := storage.NewSignedDisk(inner, storage.SignedConfig{Secret: []byte(testSecret), BaseURL: "/a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := storage.NewSignedDisk(inner, storage.SignedConfig{Secret: []byte(testSecret), BaseURL: "/b"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := a.SignedURL(ctx, "doc.txt", 0)
	serve := func(h http.Handler, method, target string, body io.Reader) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(method, target, body))
		return rec.Code
	}
	if code := serve(a.Handler(), "GET", u, nil); code != 200 {
		t.Fatalf("own mount = %d", code)
	}
	if code := serve(b.Handler(), "GET", strings.Replace(u, "/a/", "/b/", 1), nil); code != 403 {
		t.Errorf("download replayed on another mount = %d", code)
	}
	up, _ := a.PresignPut(ctx, "up.txt", storage.UploadSignOptions{})
	if code := serve(b.Handler(), "PUT", strings.Replace(up.URL, "/a/", "/b/", 1), strings.NewReader("x")); code != 403 {
		t.Errorf("upload replayed on another mount = %d", code)
	}
	abs, err := storage.NewSignedDisk(inner, storage.SignedConfig{Secret: []byte(testSecret), BaseURL: "http://localhost:3000/a"})
	if err != nil {
		t.Fatal(err)
	}
	cli, _ := abs.SignedURL(ctx, "doc.txt", 0)
	if code := serve(a.Handler(), "GET", strings.TrimPrefix(cli, "http://localhost:3000"), nil); code != 200 {
		t.Errorf("absolute BaseURL with the same path = %d", code)
	}
	post, _ := a.PresignPost(ctx, "form.txt", storage.UploadSignOptions{})
	srv := httptest.NewServer(b.Handler())
	defer srv.Close()
	if code := postForm(t, srv.URL+"/b/", post.Fields, strings.NewReader("x")); code != 403 {
		t.Errorf("form replayed on another mount = %d", code)
	}
}

func TestSignedDiskRejectsSpoofedContent(t *testing.T) {
	ctx := context.Background()
	inner := storage.Memory()
	s := newSigned(t, inner, nil)
	srv := httptest.NewServer(http.StripPrefix("/_fletch/storage", s.Handler()))
	defer srv.Close()
	put := func(target, ct, body string) int {
		req, _ := http.NewRequest("PUT", srv.URL+target, strings.NewReader(body))
		req.Header.Set("Content-Type", ct)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	html := "<!DOCTYPE html><html><script>alert(1)</script></html>"
	up, _ := s.PresignPut(ctx, "img.png", storage.UploadSignOptions{ContentType: "image/png"})
	if code := put(up.URL, "image/png", html); code != 415 {
		t.Errorf("HTML as image/png = %d", code)
	}
	if _, err := inner.Stat(ctx, "img.png"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("spoofed upload stored: %v", err)
	}
	if code := put(up.URL, "image/png", pngSig+"rest"); code != 201 {
		t.Errorf("real PNG = %d", code)
	}
	txt, _ := s.PresignPut(ctx, "note.txt", storage.UploadSignOptions{ContentType: "text/plain"})
	if code := put(txt.URL, "text/plain; charset=utf-8", "hello"); code != 201 {
		t.Errorf("text/plain with charset = %d", code)
	}
	post, _ := s.PresignPost(ctx, "form.png", storage.UploadSignOptions{ContentType: "image/png"})
	if code := postForm(t, srv.URL+post.URL, post.Fields, strings.NewReader(html)); code != 415 {
		t.Errorf("POST HTML as image/png = %d", code)
	}
	if _, err := inner.Stat(ctx, "form.png"); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("spoofed form upload stored: %v", err)
	}
}

func TestContentTypeMatches(t *testing.T) {
	gif := "GIF89a\x01\x00\x01\x00"
	jpeg := "\xff\xd8\xff\xe0\x00\x10JFIF"
	html := "<html><body>hi</body></html>"
	cases := []struct {
		declared, body string
		want           bool
	}{
		{"image/png", pngSig, true},
		{"image/png", html, false},
		{"image/png", "plain words", false},
		{"image/png", gif, false},
		{"image/jpeg", jpeg, true},
		{"image/jpg", jpeg, true},
		{"image/heic", "\x00\x00\x00\x18ftypheic", true},
		{"image/heic", html, false},
		{"image/svg+xml", `<?xml version="1.0"?><svg></svg>`, true},
		{"text/plain", "hello", true},
		{"text/plain; charset=utf-8", "hello", true},
		{"text/csv", "a,b\n1,2", true},
		{"text/csv", html, false},
		{"text/csv", pngSig, false},
		{"application/json", `{"a":1}`, true},
		{"application/pdf", "%PDF-1.7", true},
		{"application/pdf", html, false},
		{"application/pdf", gif, false},
		{"text/html", html, true},
		{"application/octet-stream", html, true},
		{"not a type", "x", false},
		{"image/png", "", true},
	}
	for _, c := range cases {
		if got := storage.ContentTypeMatches(c.declared, []byte(c.body)); got != c.want {
			t.Errorf("ContentTypeMatches(%q, %q) = %v, want %v", c.declared, c.body, got, c.want)
		}
	}
}
