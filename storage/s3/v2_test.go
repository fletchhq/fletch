package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/storage"
	"github.com/fletchhq/fletch/storage/storagetest"
)

func newV2(t *testing.T, opts ...Option) (*fakeS3, *Store) {
	t.Helper()

	f := newFake(t, "bkt", false, "us-east-1")
	base := []Option{Bucket("bkt"), Endpoint(f.srv.URL), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client())}
	return f, New(append(base, opts...)...)
}

func TestExtendedSuite(t *testing.T) {
	storagetest.RunExtendedSuite(t, func(t *testing.T) storage.Store {
		t.Helper()

		_, s := newV2(t)
		return s
	})
	storagetest.RunExtendedSuite(t, func(t *testing.T) storage.Store {
		t.Helper()

		_, s := newV2(t, Prefix("tenant/7"))
		return s
	})
}

func TestPutWithOptionsHeaders(t *testing.T) {
	f, s := newV2(t)
	ctx := context.Background()
	m, err := s.PutWithOptions(ctx, "pub/logo.png", strings.NewReader("\x89PNG\r\n\x1a\nrest"), storage.PutOptions{
		CacheControl: "public, max-age=31536000", ContentDisposition: "inline", Visibility: storage.VisibilityPublic,
		Metadata: map[string]string{"owner": "u1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if m.ContentType != "image/png" || m.SHA256 == "" || m.ETag == "" || m.Size != 12 {
		t.Fatalf("meta = %+v", m)
	}
	h := f.objects["pub/logo.png"].hdr
	want := map[string]string{
		"Content-Type": "image/png", "Cache-Control": "public, max-age=31536000", "Content-Disposition": "inline",
		"X-Amz-Acl": "public-read", "X-Amz-Meta-Owner": "u1", "X-Amz-Meta-Fletch-Visibility": "public", "X-Amz-Meta-Fletch-Sha256": m.SHA256,
	}
	for k, v := range want {
		if h.Get(k) != v {
			t.Errorf("%s = %q want %q", k, h.Get(k), v)
		}
	}
	got, err := s.StatMeta(ctx, "pub/logo.png")
	if err != nil {
		t.Fatal(err)
	}
	if got.Visibility != storage.VisibilityPublic || got.SHA256 != m.SHA256 || len(got.Metadata) != 1 || got.Metadata["owner"] != "u1" {
		t.Fatalf("stat = %+v", got)
	}

	if _, err := s.PutWithOptions(ctx, "priv/a", strings.NewReader("x"), storage.PutOptions{Visibility: storage.VisibilityPrivate}); err != nil {
		t.Fatal(err)
	}
	if acl := f.objects["priv/a"].hdr.Get("X-Amz-Acl"); acl != "" {
		t.Fatalf("private object sent ACL %q", acl)
	}
	for _, bad := range []storage.PutOptions{
		{Metadata: map[string]string{"Upper": "x"}},
		{Metadata: map[string]string{"fletch-sha256": "x"}},
		{Metadata: map[string]string{"ok": "café"}},
		{CacheControl: "a\r\nX-Evil: 1"},
		{Visibility: "world"},
	} {
		if _, err := s.PutWithOptions(ctx, "bad", strings.NewReader("x"), bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestPutWithOptionsMultipart(t *testing.T) {
	m := newMPServer(t)
	s := m.store(PartSize(5 << 20))
	body := strings.Repeat("a", 11<<20)
	meta, err := s.PutWithOptions(context.Background(), "big", strings.NewReader(body), storage.PutOptions{ContentType: "application/x-big", Metadata: map[string]string{"k": "v"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.created) != 1 || m.created[0].Get("Content-Type") != "application/x-big" || m.created[0].Get("X-Amz-Meta-K") != "v" {
		t.Fatalf("initiate headers = %v", m.created)
	}
	if meta.Size != int64(len(body)) || meta.SHA256 == "" {
		t.Fatalf("meta = %+v", meta)
	}
}

func TestListDelimiterAndCursor(t *testing.T) {
	_, s := newV2(t, Prefix("p"))
	ctx := context.Background()
	for _, k := range []string{"a/1", "a/2", "a/x/3", "b"} {
		if err := s.Put(ctx, k, strings.NewReader("x")); err != nil {
			t.Fatal(err)
		}
	}
	page, err := s.List(ctx, "", storage.ListOptions{Delimiter: "/", Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Prefixes) != 1 || page.Prefixes[0] != "a/" || page.NextCursor == "" {
		t.Fatalf("page = %+v", page)
	}
	page2, err := s.List(ctx, "", storage.ListOptions{Delimiter: "/", Cursor: page.NextCursor})
	if err != nil || len(page2.Objects) != 1 || page2.Objects[0].Key != "b" || page2.NextCursor != "" {
		t.Fatalf("page2 = %+v %v", page2, err)
	}
	for _, p := range []string{"/x", "../x", "a/../b"} {
		if _, err := s.List(ctx, p, storage.ListOptions{}); !errors.Is(err, storage.ErrInvalidKey) {
			t.Errorf("List(%q) = %v", p, err)
		}
	}
}

func TestListSendsQuery(t *testing.T) {
	var got string
	srv := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RawQuery
		fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>tok+2/=</NextContinuationToken><Contents><Key>k1</Key><Size>3</Size><ETag>"e"</ETag><LastModified>2026-01-02T03:04:05Z</LastModified></Contents></ListBucketResult>`)
	})
	page, err := srv.List(context.Background(), "a b/", storage.ListOptions{Delimiter: "/", Cursor: "tok+1/=", Limit: 5000})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"continuation-token=tok%2B1%2F%3D", "delimiter=%2F", "list-type=2", "max-keys=1000", "prefix=a%20b%2F"} {
		if !strings.Contains(got, want) {
			t.Errorf("query %q lacks %q", got, want)
		}
	}
	if page.NextCursor != "tok+2/=" || len(page.Objects) != 1 || page.Objects[0].ETag != `"e"` || page.Objects[0].ModTime.Year() != 2026 {
		t.Fatalf("page = %+v", page)
	}
}

func newRecorder(t *testing.T, h http.HandlerFunc) *Store {
	t.Helper()

	f := newFake(t, "bkt", false, "us-east-1")
	f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := f.verify(r); err != nil {
			t.Errorf("verify: %v", err)
		}
		h(w, r)
	})
	return New(Bucket("bkt"), Endpoint(f.srv.URL), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client()))
}

func TestCopyEncodesSourceAndChecksBodyErrors(t *testing.T) {
	f, s := newV2(t, Prefix("root"))
	ctx := context.Background()
	if _, err := s.PutWithOptions(ctx, "dir/a file+%.txt", strings.NewReader("hi"), storage.PutOptions{Visibility: storage.VisibilityPublic, Metadata: map[string]string{"k": "v"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Copy(ctx, "dir/a file+%.txt", "copy/b.txt"); err != nil {
		t.Fatal(err)
	}
	var src string
	for _, h := range f.headers {
		if v := h.Get("X-Amz-Copy-Source"); v != "" {
			src = v
		}
	}
	if src != "bkt/root/dir/a%20file%2B%25.txt" {
		t.Fatalf("copy source = %q", src)
	}
	o := f.objects["root/copy/b.txt"]
	if string(o.data) != "hi" || o.hdr.Get("X-Amz-Acl") != "public-read" || o.hdr.Get("X-Amz-Meta-K") != "v" {
		t.Fatalf("copied = %q %v", o.data, o.hdr)
	}
	f.copyBodyError = true
	if err := s.Copy(ctx, "dir/a file+%.txt", "copy/c.txt"); err == nil || !strings.Contains(err.Error(), "InternalError") {
		t.Fatalf("200-with-error copy = %v", err)
	}
}

func TestDeleteManyChunksAndReportsErrors(t *testing.T) {
	f, s := newV2(t)
	ctx := context.Background()
	var keys []string
	for i := range 2500 {
		k := fmt.Sprintf("k/%04d", i)
		keys = append(keys, k)
		f.objects[k] = object{data: []byte("x")}
	}
	if err := s.DeleteMany(ctx, keys); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.deleteBatches) != "[1000 1000 500]" || len(f.objects) != 0 {
		t.Fatalf("batches = %v, left %d", f.deleteBatches, len(f.objects))
	}
	f.objects["k/x"] = object{data: []byte("x")}
	f.deleteFail = map[string]bool{"k/x": true}
	if err := s.DeleteMany(ctx, []string{"k/x", "k/y"}); err == nil || !strings.Contains(err.Error(), "AccessDenied") {
		t.Fatalf("failed delete = %v", err)
	}
	if err := s.DeleteMany(ctx, []string{"ok", "../bad"}); !errors.Is(err, storage.ErrInvalidKey) {
		t.Fatalf("bad key = %v", err)
	}
	f.objects["ctl\x01key"] = object{data: []byte("x")}
	if err := s.DeleteMany(ctx, []string{"ctl\x01key"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.objects["ctl\x01key"]; ok {
		t.Fatal("control-character key not deleted")
	}
}

func TestOpenRangeHeadersAndFallback(t *testing.T) {
	f, s := newV2(t)
	ctx := context.Background()
	if err := s.Put(ctx, "r", strings.NewReader("0123456789")); err != nil {
		t.Fatal(err)
	}
	read := func(off, n int64) string {
		rc, m, err := s.OpenRange(ctx, "r", off, n)
		if err != nil {
			t.Fatalf("OpenRange(%d,%d): %v", off, n, err)
		}
		defer rc.Close()
		if m.Size != 10 {
			t.Errorf("size = %d", m.Size)
		}
		b, _ := io.ReadAll(rc)
		return string(b)
	}
	if got := read(3, 4); got != "3456" {
		t.Fatalf("range = %q", got)
	}
	if rng := f.headers[len(f.headers)-1].Get("Range"); rng != "bytes=3-6" {
		t.Fatalf("Range header = %q", rng)
	}
	if got := read(8, 0); got != "89" {
		t.Fatalf("open range = %q", got)
	}
	if rng := f.headers[len(f.headers)-1].Get("Range"); rng != "bytes=8-" {
		t.Fatalf("Range header = %q", rng)
	}
	read(0, 0)
	if rng := f.headers[len(f.headers)-1].Get("Range"); rng != "" {
		t.Fatalf("full read sent Range %q", rng)
	}
	f.ignoreRange = true
	if got := read(2, 3); got != "234" {
		t.Fatalf("server ignoring Range = %q", got)
	}
	if _, _, err := s.OpenRange(ctx, "r", 50, 0); !errors.Is(err, storage.ErrInvalidRange) {
		t.Fatalf("past end with ignored Range = %v", err)
	}
	f.ignoreRange = false
	if _, _, err := s.OpenRange(ctx, "r", 50, 0); !errors.Is(err, storage.ErrInvalidRange) {
		t.Fatalf("416 = %v", err)
	}
	if _, _, err := s.OpenRange(ctx, "r", -1, 0); !errors.Is(err, storage.ErrInvalidRange) {
		t.Fatalf("negative = %v", err)
	}
}

func TestServeObjectOverS3(t *testing.T) {
	_, s := newV2(t)
	if _, err := s.PutWithOptions(context.Background(), "v.txt", strings.NewReader("hello world"), storage.PutOptions{ContentType: "text/plain"}); err != nil {
		t.Fatal(err)
	}
	srv := newHTTP(t, func(w http.ResponseWriter, r *http.Request) { storage.ServeObject(w, r, s, "v.txt") })
	req, _ := http.NewRequest("GET", srv, nil)
	req.Header.Set("Range", "bytes=6-10")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 206 || string(b) != "world" {
		t.Fatalf("served = %d %q", resp.StatusCode, b)
	}
}

func newHTTP(t *testing.T, h http.HandlerFunc) string {
	t.Helper()

	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestPresets(t *testing.T) {
	r2, err := R2("abc123", "media", Credentials(testAccess, testSecret))
	if err != nil {
		t.Fatal(err)
	}
	if r2.endpoint != "https://abc123.r2.cloudflarestorage.com" || r2.region != "auto" || !r2.usePathStyle() || r2.bucket != "media" {
		t.Fatalf("r2 = %+v", r2.Describe())
	}
	u, _ := r2.target("k", nil)
	if u.String() != "https://abc123.r2.cloudflarestorage.com/media/k" {
		t.Fatalf("r2 url = %s", u)
	}
	mi, err := MinIO("http://localhost:9000", "dev")
	if err != nil {
		t.Fatal(err)
	}
	if mi.region != "us-east-1" || !mi.usePathStyle() {
		t.Fatalf("minio = %+v", mi.Describe())
	}
	if mi2, _ := MinIO("http://localhost:9000", "dev", Region("eu-west-1")); mi2.region != "eu-west-1" {
		t.Fatalf("minio region override = %q", mi2.region)
	}
	sp, err := Spaces("nyc3", "assets")
	if err != nil {
		t.Fatal(err)
	}
	if sp.endpoint != "https://nyc3.digitaloceanspaces.com" || sp.region != "nyc3" {
		t.Fatalf("spaces = %+v", sp.Describe())
	}
	for name, fn := range map[string]func() (*Store, error){
		"r2 bad account":   func() (*Store, error) { return R2("evil.com/x", "b") },
		"r2 no bucket":     func() (*Store, error) { return R2("abc", "") },
		"minio bad scheme": func() (*Store, error) { return MinIO("ftp://h", "b") },
		"minio userinfo":   func() (*Store, error) { return MinIO("http://u:p@h", "b") },
		"minio no bucket":  func() (*Store, error) { return MinIO("http://h:9000", "") },
		"spaces bad":       func() (*Store, error) { return Spaces("nyc3.evil", "b") },
		"spaces no bucket": func() (*Store, error) { return Spaces("nyc3", "") },
	} {
		if _, err := fn(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	f := newFake(t, "media", false, "auto")
	s, err := R2("abc123", "media", Endpoint(f.srv.URL), Credentials(testAccess, testSecret), HTTPClient(f.srv.Client()))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Put(context.Background(), "k", strings.NewReader("x")); err != nil {
		t.Fatalf("r2 preset round trip: %v", err)
	}
}

func TestCapabilitiesReportsAll(t *testing.T) {
	_, s := newV2(t)
	if got := strings.Join(storage.Capabilities(s), ","); got != "list,copy,batch_delete,range,options,meta,upload_signer" {
		t.Fatalf("caps = %s", got)
	}
}
