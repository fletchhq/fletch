package blob_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/blob"
)

func readBlob(t *testing.T, svc *blob.Service, id string) string {
	t.Helper()
	rc, _, err := svc.OpenBlob(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestReusedUploadCredentialCannotChangeConfirmedBlob(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	content := "original bytes!"
	up, err := e.svc.CreateDirectUpload(ctx, blob.DirectUploadRequest{Disk: "uploads", Filename: "a.txt", ContentType: "text/plain", ByteSize: int64(len(content))})
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]any{"Content-Type": "text/plain"}
	if c := doPut(t, e.srv.URL+up.URL, headers, content); c != 201 {
		t.Fatalf("PUT = %d", c)
	}
	b, err := e.svc.ConfirmDirectUpload(ctx, up.Blob.ID)
	if err != nil {
		t.Fatal(err)
	}
	if b.Key == up.Blob.Key || !strings.HasPrefix(b.Key, "blobs/") {
		t.Fatalf("confirmed key %q is the staging key %q", b.Key, up.Blob.Key)
	}

	// The URL is still valid: the same credential uploads new bytes.
	evil := "replaced bytes!"
	if c := doPut(t, e.srv.URL+up.URL, headers, evil); c != 201 {
		t.Fatalf("second PUT = %d", c)
	}
	if got := readBlob(t, e.svc, b.ID); got != content {
		t.Fatalf("OpenBlob = %q after credential reuse, want %q", got, content)
	}
	again, err := e.svc.ConfirmDirectUpload(ctx, b.ID)
	if err != nil || again.Key != b.Key || again.Checksum != sum(content) {
		t.Fatalf("re-confirm = %+v %v", again, err)
	}
	if got := readBlob(t, e.svc, b.ID); got != content {
		t.Fatalf("OpenBlob = %q after re-confirm", got)
	}
}

func TestConfirmRejectsSpoofedContentType(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	html := "<html><script>alert(1)</script></html>"
	up, err := e.svc.CreateDirectUpload(ctx, blob.DirectUploadRequest{Disk: "uploads", Filename: "a.png", ContentType: "image/png", ByteSize: int64(len(html))})
	if err != nil {
		t.Fatal(err)
	}
	// Bypass the signed URL, which also sniffs, to stage HTML labeled PNG.
	if _, err := storage.PutWithOptions(ctx, e.signed, up.Blob.Key, strings.NewReader(html), storage.PutOptions{ContentType: "image/png"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ConfirmDirectUpload(ctx, up.Blob.ID); !errors.Is(err, blob.ErrUploadMismatch) {
		t.Fatalf("HTML confirmed as image/png: %v", err)
	}
	if b, _ := e.svc.FindBlob(ctx, up.Blob.ID); b.Status != blob.StatusPending {
		t.Fatalf("status = %s", b.Status)
	}
	// With no stored Content-Type the bytes are still checked.
	if _, err := storage.PutWithOptions(ctx, e.signed, up.Blob.Key, strings.NewReader(html), storage.PutOptions{ContentType: "application/x-unknown"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.ConfirmDirectUpload(ctx, up.Blob.ID); !errors.Is(err, blob.ErrUploadMismatch) {
		t.Fatalf("HTML with another stored type confirmed: %v", err)
	}
}

func TestDirectUploadHandlerRejectsTrailingJSON(t *testing.T) {
	e := newEnv(t)
	for _, body := range []string{
		`{"filename":"a","content_type":"text/plain","byte_size":3} {"byte_size":999999999}`,
		`{"filename":"a","content_type":"text/plain","byte_size":3} x`,
	} {
		resp, err := http.Post(e.srv.URL+"/direct/", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 400 {
			t.Errorf("trailing input %q = %d", body, resp.StatusCode)
		}
	}
}

type failingRepo struct {
	*blob.SQLRepository
}

var errSecretDB = errors.New(`pq: password authentication failed for user "admin" at db.internal:5432`)

func (failingRepo) CreateBlob(context.Context, blob.Blob) error { return errSecretDB }
func (failingRepo) FindBlob(context.Context, string) (blob.Blob, error) {
	return blob.Blob{}, errSecretDB
}

func TestDirectUploadHandlerHidesInternalErrors(t *testing.T) {
	e := newEnv(t)
	m := storage.NewManager("uploads", e.signed)
	svc, err := blob.NewService(m, failingRepo{e.repo})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(svc.DirectUploadHandler(blob.DirectUploadHandlerOptions{}))
	defer srv.Close()
	code, out := postJSON(t, srv.URL, map[string]any{"filename": "a", "content_type": "text/plain", "byte_size": 3})
	if code != 500 || out["error"] != "internal error" {
		t.Fatalf("create = %d %v", code, out)
	}
	code, out = postJSON(t, srv.URL+"/"+strings.Repeat("ab", 16)+"/confirm", nil)
	if code != 500 || out["error"] != "internal error" {
		t.Fatalf("confirm = %d %v", code, out)
	}
	if code, out := postJSON(t, srv.URL, map[string]any{"filename": "a", "byte_size": 3, "checksum": "XYZ"}); code != 400 || !strings.Contains(out["error"].(string), "checksum") {
		t.Fatalf("validation error = %d %v", code, out)
	}
}

func TestPurgeKeepsPendingUploadWithValidCredential(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	up, err := e.svc.CreateDirectUpload(ctx, blob.DirectUploadRequest{Disk: "uploads", Filename: "p.txt", ContentType: "text/plain", ByteSize: 5, Expires: 72 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if up.Blob.ExpiresAt == nil || !up.Blob.ExpiresAt.Equal(up.Expires) {
		t.Fatalf("ExpiresAt = %v, upload expires %v", up.Blob.ExpiresAt, up.Expires)
	}
	if c := doPut(t, e.srv.URL+up.URL, map[string]any{"Content-Type": "text/plain"}, "hello"); c != 201 {
		t.Fatalf("PUT = %d", c)
	}
	*e.now = e.now.Add(48 * time.Hour)
	if n, err := e.svc.PurgeUnattached(ctx, 24*time.Hour); err != nil || n != 0 {
		t.Fatalf("purged %d, %v; the upload URL is still valid", n, err)
	}
	if _, err := e.svc.FindBlob(ctx, up.Blob.ID); err != nil {
		t.Fatalf("pending blob purged early: %v", err)
	}
	if _, err := e.signed.Stat(ctx, up.Blob.Key); err != nil {
		t.Fatalf("staged object purged early: %v", err)
	}
	*e.now = e.now.Add(25 * time.Hour)
	if n, err := e.svc.PurgeUnattached(ctx, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("purged %d, %v after expiry", n, err)
	}
	if _, err := e.signed.Stat(ctx, up.Blob.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("staged object kept: %v", err)
	}
}

func TestPurgeKeepsConfirmedUploadWithValidCredential(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	up, err := e.svc.CreateDirectUpload(ctx, blob.DirectUploadRequest{Disk: "uploads", Filename: "r.txt", ContentType: "text/plain", ByteSize: 5, Expires: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if c := doPut(t, e.srv.URL+up.URL, map[string]any{"Content-Type": "text/plain"}, "hello"); c != 201 {
		t.Fatalf("PUT = %d", c)
	}
	b, err := e.svc.ConfirmDirectUpload(ctx, up.Blob.ID)
	if err != nil || b.Status != blob.StatusReady {
		t.Fatalf("confirm = %+v %v", b, err)
	}
	*e.now = e.now.Add(time.Minute)
	if n, err := e.svc.PurgeUnattached(ctx, 0); err != nil || n != 0 {
		t.Fatalf("purged %d, %v; the upload URL is still valid", n, err)
	}
	if _, err := e.svc.FindBlob(ctx, b.ID); err != nil {
		t.Fatalf("confirmed blob purged early: %v", err)
	}
	// At expires_at + 500ms SignedDisk still accepts the credential (Unix-second granularity).
	*e.now = up.Expires.Add(500 * time.Millisecond)
	if n, err := e.svc.PurgeUnattached(ctx, 0); err != nil || n != 0 {
		t.Fatalf("purged %d, %v within expiry second while credential is still valid", n, err)
	}
	*e.now = up.Expires.Add(2 * time.Second)
	if n, err := e.svc.PurgeUnattached(ctx, 0); err != nil || n != 1 {
		t.Fatalf("purged %d, %v after expiry", n, err)
	}
	if _, err := e.svc.FindBlob(ctx, b.ID); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("FindBlob after purge = %v", err)
	}
}

// flakyStore fails Delete while broken is set.
type flakyStore struct {
	storage.Store
	broken atomic.Bool
}

func (f *flakyStore) Delete(ctx context.Context, key string) error {
	if f.broken.Load() {
		return errors.New("storage unavailable")
	}
	return f.Store.Delete(ctx, key)
}

func TestPurgeKeepsRowWhenObjectDeleteFails(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	flaky := &flakyStore{Store: storage.Memory()}
	svc, err := blob.NewService(storage.NewManager("flaky", flaky), e.repo, blob.WithClock(func() time.Time { return *e.now }))
	if err != nil {
		t.Fatal(err)
	}
	b, err := svc.Upload(ctx, "", "f.txt", "text/plain", strings.NewReader("data"), blob.UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	*e.now = e.now.Add(48 * time.Hour)
	flaky.broken.Store(true)
	if n, err := svc.PurgeUnattached(ctx, 24*time.Hour); err == nil || n != 0 {
		t.Fatalf("purge with failing storage = %d, %v", n, err)
	}
	got, err := svc.FindBlob(ctx, b.ID)
	if err != nil {
		t.Fatalf("row deleted although its object was not: %v", err)
	}
	if got.Status != blob.StatusPurging {
		t.Fatalf("status = %s", got.Status)
	}
	if _, err := svc.AttachOne(ctx, "users", "1", "file", b.ID); !errors.Is(err, blob.ErrNotReady) {
		t.Fatalf("attach while purging = %v", err)
	}
	if _, err := flaky.Stat(ctx, b.Key); err != nil {
		t.Fatalf("object = %v", err)
	}
	flaky.broken.Store(false)
	if n, err := svc.PurgeUnattached(ctx, 24*time.Hour); err != nil || n != 1 {
		t.Fatalf("retry purged %d, %v", n, err)
	}
	if _, err := svc.FindBlob(ctx, b.ID); !errors.Is(err, blob.ErrNotFound) {
		t.Fatalf("row kept after retry: %v", err)
	}
	if _, err := flaky.Stat(ctx, b.Key); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("object kept after retry: %v", err)
	}
}
