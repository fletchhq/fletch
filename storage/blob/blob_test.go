package blob_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/blob"
	_ "modernc.org/sqlite"
)

type env struct {
	svc    *blob.Service
	repo   *blob.SQLRepository
	local  storage.Store
	signed *storage.SignedDisk
	now    *time.Time
	srv    *httptest.Server
}

func newEnv(t *testing.T) *env {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "blobs.db")+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	repo, err := blob.NewSQLRepository(db, blob.DialectSQLite)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := repo.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repo.Migrate(ctx); err != nil {
		t.Fatalf("second migrate: %v", err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	e := &env{repo: repo, now: &now, local: storage.Memory()}
	clock := func() time.Time { return *e.now }
	e.signed, err = storage.NewSignedDisk(storage.Disk(t.TempDir()), storage.SignedConfig{Secret: []byte("test-secret-test-secret-test-sec"), BaseURL: "/_fletch/storage", Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	m := storage.NewManager("local", e.local)
	if err := m.Register("uploads", e.signed); err != nil {
		t.Fatal(err)
	}
	e.svc, err = blob.NewService(m, repo, blob.WithClock(clock))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/_fletch/storage/", e.signed.Handler())
	mux.Handle("/direct/", http.StripPrefix("/direct", e.svc.DirectUploadHandler(blob.DirectUploadHandlerOptions{Disk: "uploads", MaxSize: 1 << 20, AllowedContentTypes: []string{"image/*", "text/plain"}})))
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	return e
}

func sum(b string) string {
	h := sha256.Sum256([]byte(b))
	return hex.EncodeToString(h[:])
}

func TestUploadAndOpen(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b, err := e.svc.Upload(ctx, "", "../../etc/My Photo.png", "", strings.NewReader("\x89PNG\r\n\x1a\nbody"), blob.UploadOptions{Metadata: map[string]string{"w": "10"}})
	if err != nil {
		t.Fatal(err)
	}
	if b.Disk != "local" || b.Filename != "My Photo.png" || b.ContentType != "image/png" || b.ByteSize != 12 || b.Checksum != sum("\x89PNG\r\n\x1a\nbody") || b.Status != blob.StatusReady {
		t.Fatalf("blob = %+v", b)
	}
	if !strings.HasPrefix(b.Key, "blobs/"+b.ID[:2]+"/"+b.ID[2:4]+"/") {
		t.Fatalf("key = %q", b.Key)
	}
	got, err := e.svc.FindBlob(ctx, b.ID)
	if err != nil || got.Metadata["w"] != "10" || !got.CreatedAt.Equal(b.CreatedAt) || got.Checksum != b.Checksum {
		t.Fatalf("found = %+v %v", got, err)
	}
	rc, _, err := e.svc.OpenBlob(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(rc)
	rc.Close()
	if string(data) != "\x89PNG\r\n\x1a\nbody" {
		t.Fatalf("data = %q", data)
	}
	if _, err := e.svc.FindBlob(ctx, "nope"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
	if _, err := e.svc.SignedBlobURL(ctx, b.ID, time.Minute); !errors.Is(err, storage.ErrUnsupported) {
		t.Fatalf("memory disk signed URL = %v", err)
	}
	if _, err := e.svc.Upload(ctx, "nope", "f", "", strings.NewReader("x"), blob.UploadOptions{}); !errors.Is(err, storage.ErrUnknownDisk) {
		t.Fatalf("unknown disk = %v", err)
	}

	sb, err := e.svc.Upload(ctx, "uploads", "a.txt", "text/plain", strings.NewReader("signed"), blob.UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	u, err := e.svc.SignedBlobURL(ctx, sb.ID, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get(e.srv.URL + u)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "signed" {
		t.Fatalf("signed download = %d %q", resp.StatusCode, body)
	}
}

func TestSanitizeFilename(t *testing.T) {
	for in, want := range map[string]string{
		"a/b/c.txt": "c.txt", `C:\Users\x\evil.exe`: "evil.exe", "": "blob", "..": "blob", "  x\x00y\n.txt ": "xy.txt",
		`q"uote.txt`: "quote.txt", strings.Repeat("é", 200): strings.Repeat("é", 127),
	} {
		if got := blob.SanitizeFilename(in); got != want {
			t.Errorf("SanitizeFilename(%q) = %q want %q", in, got, want)
		}
	}
}

func TestAttachReplaceDetach(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	up := func(s string) blob.Blob {
		b, err := e.svc.Upload(ctx, "", s+".txt", "", strings.NewReader(s), blob.UploadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	a1, a2, g1, g2 := up("a1"), up("a2"), up("g1"), up("g2")
	if _, err := e.svc.AttachOne(ctx, "users", "42", "avatar", a1.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AttachOne(ctx, "users", "42", "avatar", a2.ID); !errors.Is(err, blob.ErrAlreadyAttached) {
		t.Fatalf("second AttachOne = %v", err)
	}
	att, old, err := e.svc.ReplaceOne(ctx, "users", "42", "avatar", a2.ID)
	if err != nil || len(old) != 1 || old[0].BlobID != a1.ID || att.BlobID != a2.ID {
		t.Fatalf("replace = %+v %+v %v", att, old, err)
	}
	got, _ := e.svc.FindAttachments(ctx, "users", "42", "avatar")
	if len(got) != 1 || got[0].BlobID != a2.ID {
		t.Fatalf("after replace = %+v", got)
	}
	if _, err := e.svc.AttachMany(ctx, "users", "42", "gallery", g1.ID, g2.ID); err != nil {
		t.Fatal(err)
	}
	if all, _ := e.svc.FindAttachments(ctx, "users", "42", ""); len(all) != 3 {
		t.Fatalf("all attachments = %+v", all)
	}
	if _, err := e.svc.AttachMany(ctx, "users", "42", "gallery", "missing"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("attach missing = %v", err)
	}
	if _, _, err := e.svc.ReplaceOne(ctx, "users", "42", "avatar", "missing"); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("replace with missing = %v", err)
	}
	if got, _ := e.svc.FindAttachments(ctx, "users", "42", "avatar"); len(got) != 1 || got[0].BlobID != a2.ID {
		t.Fatalf("failed replace was not rolled back: %+v", got)
	}
	gone, err := e.svc.Detach(ctx, "users", "42", "gallery")
	if err != nil || len(gone) != 2 {
		t.Fatalf("detach = %+v %v", gone, err)
	}
	if got, _ := e.svc.FindAttachments(ctx, "users", "42", "gallery"); len(got) != 0 {
		t.Fatalf("after detach = %+v", got)
	}
	if _, err := e.svc.AttachOne(ctx, "", "42", "x", a1.ID); err == nil {
		t.Fatal("empty record type accepted")
	}
}

func postJSON(t *testing.T, url string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(url, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp.StatusCode, out
}

func doPut(t *testing.T, url string, headers map[string]any, body string) int {
	t.Helper()
	req, _ := http.NewRequest("PUT", url, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v.(string))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func TestDirectUploadPutFlow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	content := "hello direct upload"
	code, out := postJSON(t, e.srv.URL+"/direct/", map[string]any{"filename": "notes.txt", "content_type": "text/plain", "byte_size": len(content), "checksum": sum(content)})
	if code != 201 {
		t.Fatalf("create = %d %v", code, out)
	}
	b := out["blob"].(map[string]any)
	id := b["id"].(string)
	if b["status"] != "pending" || b["disk"] != "uploads" || out["method"] != "PUT" {
		t.Fatalf("created = %v", out)
	}
	code, out2 := postJSON(t, e.srv.URL+"/direct/"+id+"/confirm", nil)
	if code != 422 || !strings.Contains(out2["error"].(string), "not found") {
		t.Fatalf("confirm before upload = %d %v", code, out2)
	}
	headers, _ := out["headers"].(map[string]any)
	if c := doPut(t, e.srv.URL+out["url"].(string), headers, content); c != 201 {
		t.Fatalf("PUT = %d", c)
	}
	code, out2 = postJSON(t, e.srv.URL+"/direct/"+id+"/confirm", nil)
	if code != 200 || out2["status"] != "ready" || out2["checksum"] != sum(content) {
		t.Fatalf("confirm = %d %v", code, out2)
	}
	if code, again := postJSON(t, e.srv.URL+"/direct/"+id+"/confirm", nil); code != 200 || again["status"] != "ready" {
		t.Fatalf("second confirm = %d", code)
	}
	if _, err := e.svc.AttachOne(ctx, "posts", "1", "file", id); err != nil {
		t.Fatalf("attach confirmed upload: %v", err)
	}

	// Declared checksum does not match the bytes: rejected and removed.
	evil := strings.Repeat("x", len(content))
	_, out = postJSON(t, e.srv.URL+"/direct/", map[string]any{"filename": "n.txt", "content_type": "text/plain", "byte_size": len(content), "checksum": sum(content)})
	id2 := out["blob"].(map[string]any)["id"].(string)
	if c := doPut(t, e.srv.URL+out["url"].(string), out["headers"].(map[string]any), evil); c != 201 {
		t.Fatalf("PUT = %d", c)
	}
	code, out2 = postJSON(t, e.srv.URL+"/direct/"+id2+"/confirm", nil)
	if code != 422 || !strings.Contains(out2["error"].(string), "SHA-256") {
		t.Fatalf("bad checksum confirm = %d %v", code, out2)
	}
	b2, _ := e.svc.FindBlob(ctx, id2)
	if b2.Status != blob.StatusPending {
		t.Fatalf("rejected blob status = %s", b2.Status)
	}
	if _, err := e.signed.Stat(ctx, b2.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("rejected object kept: %v", err)
	}
	if _, err := e.svc.AttachOne(ctx, "posts", "2", "file", id2); !errors.Is(err, blob.ErrNotReady) {
		t.Fatalf("attach pending = %v", err)
	}
	if _, _, err := e.svc.OpenBlob(ctx, id2); !errors.Is(err, blob.ErrNotReady) {
		t.Fatalf("open pending = %v", err)
	}
	// The signed PUT cannot change the declared size.
	if c := doPut(t, e.srv.URL+out["url"].(string), out["headers"].(map[string]any), content+"more"); c != 413 {
		t.Fatalf("oversize PUT = %d", c)
	}
}

func TestDirectUploadValidation(t *testing.T) {
	e := newEnv(t)
	for name, c := range map[string]struct {
		body any
		code int
	}{
		"too big":      {map[string]any{"filename": "a", "content_type": "text/plain", "byte_size": 2 << 20}, 413},
		"type":         {map[string]any{"filename": "a", "content_type": "application/x-msdownload", "byte_size": 3}, 415},
		"no type":      {map[string]any{"filename": "a", "byte_size": 3}, 415},
		"zero":         {map[string]any{"filename": "a", "content_type": "image/png", "byte_size": 0}, 400},
		"checksum":     {map[string]any{"filename": "a", "content_type": "image/png", "byte_size": 3, "checksum": "XYZ"}, 400},
		"method":       {map[string]any{"filename": "a", "content_type": "image/png", "byte_size": 3, "method": "DELETE"}, 400},
		"unknown key":  {map[string]any{"filename": "a", "content_type": "image/png", "byte_size": 3, "disk": "local"}, 400},
		"not json":     {"nope", 400},
		"family match": {map[string]any{"filename": "a", "content_type": "image/webp", "byte_size": 3}, 201},
	} {
		if code, out := postJSON(t, e.srv.URL+"/direct/", c.body); code != c.code {
			t.Errorf("%s = %d %v, want %d", name, code, out, c.code)
		}
	}
	if code, _ := postJSON(t, e.srv.URL+"/direct/zz/confirm", nil); code != 404 {
		t.Errorf("bad id confirm = %d", code)
	}
	if code, _ := postJSON(t, e.srv.URL+"/direct/"+strings.Repeat("ab", 16)+"/confirm", nil); code != 404 {
		t.Errorf("unknown id confirm = %d", code)
	}
	resp, _ := http.Get(e.srv.URL + "/direct/")
	if resp.StatusCode != 405 {
		t.Errorf("GET = %d", resp.StatusCode)
	}
	deny := httptest.NewServer(e.svc.DirectUploadHandler(blob.DirectUploadHandlerOptions{Authorize: func(*http.Request) error { return errors.New("no") }}))
	defer deny.Close()
	if code, _ := postJSON(t, deny.URL, map[string]any{"filename": "a", "byte_size": 3}); code != 403 {
		t.Errorf("unauthorized = %d", code)
	}
	if _, err := e.svc.CreateDirectUpload(context.Background(), blob.DirectUploadRequest{Disk: "local", Filename: "a", ByteSize: 3}); !errors.Is(err, storage.ErrUnsupported) {
		t.Errorf("memory disk direct upload = %v", err)
	}
}

func TestDirectUploadPostFlow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	content := "\x89PNG\r\n\x1a\npost"
	up, err := e.svc.CreateDirectUpload(ctx, blob.DirectUploadRequest{Disk: "uploads", Filename: "p.png", ContentType: "image/png", ByteSize: int64(len(content)), Method: "post"})
	if err != nil {
		t.Fatal(err)
	}
	if up.Method != "POST" || up.Fields["key"] != up.Blob.Key {
		t.Fatalf("upload = %+v", up)
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range up.Fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("mw.WriteField: %v", err)
		}
	}
	fw, _ := mw.CreateFormFile("file", "p.png")
	_, _ = fw.Write([]byte(content))
	mw.Close()
	resp, err := http.Post(e.srv.URL+up.URL, mw.FormDataContentType(), &buf)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("POST = %d", resp.StatusCode)
	}
	b, err := e.svc.ConfirmDirectUpload(ctx, up.Blob.ID)
	if err != nil || b.Status != blob.StatusReady || b.Checksum != sum(content) || b.ContentType != "image/png" {
		t.Fatalf("confirm = %+v %v", b, err)
	}
}

func TestConfirmRejectsWrongTypeAndSize(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	up, err := e.svc.CreateDirectUpload(ctx, blob.DirectUploadRequest{Disk: "uploads", Filename: "a.png", ContentType: "image/png", ByteSize: 4})
	if err != nil {
		t.Fatal(err)
	}
	// Bypass the signed URL to plant an object that breaks the declaration.
	if _, err := storage.PutWithOptions(ctx, e.signed, up.Blob.Key, strings.NewReader("<html>"), storage.PutOptions{ContentType: "text/html"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ConfirmDirectUpload(ctx, up.Blob.ID); !errors.Is(err, blob.ErrUploadMismatch) || !strings.Contains(err.Error(), "size") {
		t.Fatalf("size mismatch = %v", err)
	}
	if _, err := storage.PutWithOptions(ctx, e.signed, up.Blob.Key, strings.NewReader("<ht>"), storage.PutOptions{ContentType: "text/html"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ConfirmDirectUpload(ctx, up.Blob.ID); !errors.Is(err, blob.ErrUploadMismatch) || !strings.Contains(err.Error(), "content type") {
		t.Fatalf("type mismatch = %v", err)
	}
}

func TestPurgeUnattached(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	old := func(name string) blob.Blob {
		b, err := e.svc.Upload(ctx, "", name, "", strings.NewReader(name), blob.UploadOptions{})
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	attached, orphan := old("attached"), old("orphan")
	pending, err := e.svc.CreateDirectUpload(ctx, blob.DirectUploadRequest{Disk: "uploads", Filename: "p", ContentType: "text/plain", ByteSize: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.AttachOne(ctx, "users", "1", "avatar", attached.ID); err != nil {
		t.Fatal(err)
	}
	*e.now = e.now.Add(48 * time.Hour)
	fresh := old("fresh")

	n, err := e.svc.PurgeUnattached(ctx, 24*time.Hour)
	if err != nil || n != 2 {
		t.Fatalf("purged %d, %v; want 2", n, err)
	}
	for _, b := range []blob.Blob{orphan, pending.Blob} {
		if _, err := e.svc.FindBlob(ctx, b.ID); !errors.Is(err, blob.ErrNotFound) {
			t.Errorf("%s row kept: %v", b.Filename, err)
		}
	}
	if _, err := e.local.Stat(ctx, orphan.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Errorf("orphan object kept: %v", err)
	}
	for _, b := range []blob.Blob{attached, fresh} {
		if _, err := e.svc.FindBlob(ctx, b.ID); err != nil {
			t.Errorf("%s purged: %v", b.Filename, err)
		}
		if _, err := e.local.Stat(ctx, b.Key); err != nil {
			t.Errorf("%s object purged: %v", b.Filename, err)
		}
	}

	if _, err := e.svc.Detach(ctx, "users", "1", "avatar"); err != nil {
		t.Fatal(err)
	}
	q := quiver.Memory()
	blob.RegisterPurgeWorker(q, e.svc)
	if (blob.PurgeUnattachedJob{}).Kind() != "storage.purge_unattached" {
		t.Fatal("kind")
	}
	if _, err := quiver.Enqueue(ctx, q, blob.PurgeUnattachedJob{OlderThan: time.Hour}); err != nil {
		t.Fatal(err)
	}
	if ran, err := q.RunDue(ctx); err != nil || ran != 1 {
		t.Fatalf("RunDue = %d %v", ran, err)
	}
	if _, err := e.svc.FindBlob(ctx, attached.ID); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("detached blob survived the purge job: %v", err)
	}
	if _, err := e.svc.FindBlob(ctx, fresh.ID); err != nil {
		t.Fatalf("fresh blob purged by job: %v", err)
	}
	if _, err := e.svc.PurgeUnattached(ctx, -time.Second); err == nil {
		t.Fatal("negative age accepted")
	}
}
