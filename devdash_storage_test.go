package fletch

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/storage"
)

func newStorageDash(t *testing.T) (*dashServer, *storage.Manager) {
	t.Helper()
	clearDevEnv(t)
	signed, err := storage.NewSignedDisk(storage.Disk(t.TempDir()), storage.SignedConfig{Secret: []byte("super-secret-signing-key"), BaseURL: "/_fletch/storage"})
	if err != nil {
		t.Fatal(err)
	}
	m := storage.NewManager("local", signed)
	if err := m.Register("scratch", storage.Memory()); err != nil {
		t.Fatal(err)
	}
	return newDashServer(t, New(WithStorageManager(m))), m
}

func putObj(t *testing.T, m *storage.Manager, disk, key, ct, body string) {
	t.Helper()
	s := m.MustDisk(disk)
	if _, err := storage.PutWithOptions(t.Context(), s, key, strings.NewReader(body), storage.PutOptions{ContentType: ct}); err != nil {
		t.Fatal(err)
	}
}

func TestDashStorageDisks(t *testing.T) {
	s, _ := newStorageDash(t)
	var out struct {
		Default string `json:"default"`
		Disks   []struct {
			Name         string            `json:"name"`
			Default      bool              `json:"default"`
			Provider     string            `json:"provider"`
			Capabilities []string          `json:"capabilities"`
			Settings     map[string]string `json:"settings"`
			CanSign      bool              `json:"can_sign"`
		} `json:"disks"`
	}
	s.json(http.MethodGet, "/api/storage/disks", nil, 200, &out)
	if out.Default != "local" || len(out.Disks) != 2 {
		t.Fatalf("disks = %+v", out)
	}
	local, scratch := out.Disks[0], out.Disks[1]
	if local.Name != "local" || !local.Default || local.Provider != "storage.signed" || !local.CanSign {
		t.Fatalf("local = %+v", local)
	}
	if local.Settings["secret"] != storage.Redacted {
		t.Fatalf("secret not redacted: %v", local.Settings)
	}
	if scratch.Name != "scratch" || scratch.Default || scratch.CanSign || len(scratch.Capabilities) == 0 {
		t.Fatalf("scratch = %+v", scratch)
	}
	_, body, _ := s.do(http.MethodGet, "/api/storage/disks", nil, nil)
	if strings.Contains(string(body), "super-secret-signing-key") {
		t.Fatal("signing key leaked")
	}
}

func TestDashStorageFallbackDisk(t *testing.T) {
	clearDevEnv(t)
	s := newDashServer(t, New(WithStorage(storage.Memory())))
	var out struct {
		Default string                  `json:"default"`
		Disks   []struct{ Name string } `json:"disks"`
	}
	s.json(http.MethodGet, "/api/storage/disks", nil, 200, &out)
	if out.Default != "default" || len(out.Disks) != 1 {
		t.Fatalf("fallback = %+v", out)
	}
}

type objectsOut struct {
	Disk       string               `json:"disk"`
	Objects    []storage.ObjectMeta `json:"objects"`
	Prefixes   []string             `json:"prefixes"`
	NextCursor string               `json:"next_cursor"`
}

func TestDashStorageObjects(t *testing.T) {
	s, m := newStorageDash(t)
	putObj(t, m, "local", "a.txt", "text/plain", "a")
	putObj(t, m, "local", "docs/b.txt", "text/plain", "bb")
	putObj(t, m, "local", "docs/c.txt", "text/plain", "ccc")
	putObj(t, m, "scratch", "only.txt", "text/plain", "x")

	var out objectsOut
	s.json(http.MethodGet, "/api/storage/objects", nil, 200, &out)
	if out.Disk != "local" || len(out.Objects) != 1 || out.Objects[0].Key != "a.txt" || len(out.Prefixes) != 1 || out.Prefixes[0] != "docs/" {
		t.Fatalf("root = %+v", out)
	}
	s.json(http.MethodGet, "/api/storage/objects?prefix=docs/", nil, 200, &out)
	if len(out.Objects) != 2 || len(out.Prefixes) != 0 {
		t.Fatalf("docs = %+v", out)
	}
	s.json(http.MethodGet, "/api/storage/objects?prefix=docs/&limit=1", nil, 200, &out)
	if len(out.Objects) != 1 || out.NextCursor == "" {
		t.Fatalf("page 1 = %+v", out)
	}
	var next objectsOut
	s.json(http.MethodGet, "/api/storage/objects?prefix=docs/&limit=1&cursor="+url.QueryEscape(out.NextCursor), nil, 200, &next)
	if len(next.Objects) != 1 || next.Objects[0].Key == out.Objects[0].Key {
		t.Fatalf("page 2 = %+v", next)
	}
	s.json(http.MethodGet, "/api/storage/objects?delimiter=&disk=local", nil, 200, &out)
	if len(out.Objects) != 3 || len(out.Prefixes) != 0 {
		t.Fatalf("flat = %+v", out)
	}
	s.json(http.MethodGet, "/api/storage/objects?disk=scratch", nil, 200, &out)
	if out.Disk != "scratch" || len(out.Objects) != 1 {
		t.Fatalf("scratch = %+v", out)
	}
	s.json(http.MethodGet, "/api/storage/objects?disk=nope", nil, 404, nil)
	s.json(http.MethodGet, "/api/storage/objects?limit=0", nil, 400, nil)
	s.json(http.MethodGet, "/api/storage/objects?prefix=../x", nil, 400, nil)
}

type objectOut struct {
	Disk        string             `json:"disk"`
	Meta        storage.ObjectMeta `json:"meta"`
	PreviewKind string             `json:"preview_kind"`
	Preview     string             `json:"preview"`
	Truncated   bool               `json:"preview_truncated"`
}

func TestDashStorageObjectDetail(t *testing.T) {
	s, m := newStorageDash(t)
	putObj(t, m, "local", "notes/a.txt", "text/plain; charset=utf-8", "hello <b>world</b>")
	putObj(t, m, "local", "pic.png", "image/png", "\x89PNG")
	putObj(t, m, "local", "blob.bin", "application/octet-stream", "\x00\x01")
	putObj(t, m, "local", "big.txt", "text/plain", strings.Repeat("x", storagePreviewLimit+500))

	var o objectOut
	s.json(http.MethodGet, "/api/storage/object?key=notes/a.txt", nil, 200, &o)
	if o.PreviewKind != "text" || o.Preview != "hello <b>world</b>" || o.Meta.Size != 18 || o.Meta.SHA256 == "" || o.Meta.ETag == "" {
		t.Fatalf("text = %+v", o)
	}
	o = objectOut{}
	s.json(http.MethodGet, "/api/storage/object?key=pic.png", nil, 200, &o)
	if o.PreviewKind != "image" || o.Preview != "" {
		t.Fatalf("image = %+v", o)
	}
	o = objectOut{}
	s.json(http.MethodGet, "/api/storage/object?key=blob.bin", nil, 200, &o)
	if o.PreviewKind != "binary" {
		t.Fatalf("binary = %+v", o)
	}
	s.json(http.MethodGet, "/api/storage/object?key=big.txt", nil, 200, &o)
	if o.PreviewKind != "text" || len(o.Preview) != storagePreviewLimit || !o.Truncated {
		t.Fatalf("big = %d %v", len(o.Preview), o.Truncated)
	}
	s.json(http.MethodGet, "/api/storage/object?key=missing.txt", nil, 404, nil)
	for _, bad := range []string{"", "../etc/passwd", "/abs", "a//b", "a/./b", "a%5Cb"} {
		s.json(http.MethodGet, "/api/storage/object?key="+bad, nil, 400, nil)
	}
	s.json(http.MethodGet, "/api/storage/object?key=notes/a.txt&disk=scratch", nil, 404, nil)
}

func TestDashStorageLargeImageIsNotPreviewed(t *testing.T) {
	s, m := newStorageDash(t)
	big := "\x89PNG\r\n\x1a\n" + strings.Repeat("\x00", maxInlineImagePreviewBytes)
	putObj(t, m, "local", "huge.png", "image/png", big)
	putObj(t, m, "local", "edge.png", "image/png", big[:maxInlineImagePreviewBytes])
	var o objectOut
	s.json(http.MethodGet, "/api/storage/object?key=huge.png", nil, 200, &o)
	if o.PreviewKind == "image" || o.PreviewKind != "image_too_large" || !o.Truncated || o.Meta.Size != int64(len(big)) {
		t.Fatalf("huge image = %+v", o)
	}
	o = objectOut{}
	s.json(http.MethodGet, "/api/storage/object?key=edge.png", nil, 200, &o)
	if o.PreviewKind != "image" || o.Truncated {
		t.Fatalf("2 MiB image = %+v", o)
	}
	if code, _, _ := s.do(http.MethodGet, "/api/storage/object?key=huge.png&raw=1", nil, nil); code != 200 {
		t.Fatalf("download of a large image = %d", code)
	}
}

func TestDashStorageRawIsInert(t *testing.T) {
	s, m := newStorageDash(t)
	putObj(t, m, "local", "evil.html", "text/html", "<script>alert(1)</script>")
	putObj(t, m, "local", "evil.svg", "image/svg+xml", `<svg onload="alert(1)"/>`)
	putObj(t, m, "local", "evil.png", "text/html", "<script>alert(1)</script>")
	putObj(t, m, "local", "fake.png", "image/png; foo=bar", "\x89PNG")
	putObj(t, m, "local", "p.webp", "image/webp", "RIFF")
	putObj(t, m, "local", "x.xml", "application/xml", "<a/>")

	for _, k := range []string{"evil.html", "evil.svg", "evil.png", "x.xml"} {
		code, body, h := s.do(http.MethodGet, "/api/storage/object?raw=1&key="+k, nil, nil)
		if code != 200 {
			t.Fatalf("%s = %d", k, code)
		}
		if !strings.HasPrefix(h.Get("Content-Disposition"), "attachment") {
			t.Fatalf("%s disposition = %q", k, h.Get("Content-Disposition"))
		}
		if h.Get("Content-Type") != "application/octet-stream" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s headers = %v", k, h)
		}
		if !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") {
			t.Fatalf("%s csp = %q", k, h.Get("Content-Security-Policy"))
		}
		if len(body) == 0 {
			t.Fatalf("%s empty", k)
		}
	}
	for k, ct := range map[string]string{"fake.png": "image/png", "p.webp": "image/webp"} {
		code, _, h := s.do(http.MethodGet, "/api/storage/object?raw=1&key="+k, nil, nil)
		if code != 200 || h.Get("Content-Type") != ct || h.Get("Content-Disposition") != "inline" || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s = %d %v", k, code, h)
		}
	}
	if code, _, _ := s.do(http.MethodGet, "/api/storage/object?raw=1&key=none.png", nil, nil); code != 404 {
		t.Fatalf("missing raw = %d", code)
	}
}

func multipartBody(t *testing.T, fields [][2]string, file, ct, content string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			t.Fatalf("mw.WriteField: %v", err)
		}
	}
	hdr := textproto.MIMEHeader{}
	hdr.Set("Content-Disposition", `form-data; name="file"; filename="`+file+`"`)
	if ct != "" {
		hdr.Set("Content-Type", ct)
	}
	w, _ := mw.CreatePart(hdr)
	_, _ = w.Write([]byte(content))
	mw.Close()
	return &buf, mw.FormDataContentType()
}

func (s *dashServer) raw(method, path string, body []byte, ctype string, withCSRF bool) (int, []byte) {
	s.t.Helper()
	req, _ := http.NewRequest(method, s.url+path, bytes.NewReader(body))
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if withCSRF {
		req.Header.Set(csrfHeader, s.csrf)
		req.Header.Set("Origin", s.url)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		s.t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return resp.StatusCode, b.Bytes()
}

func TestDashStorageUpload(t *testing.T) {
	s, m := newStorageDash(t)
	buf, ct := multipartBody(t, [][2]string{{"disk", "local"}, {"key", "up/hello.txt"}, {"visibility", "private"}}, "hello.txt", "text/plain", "hi there")
	code, body := s.raw(http.MethodPost, "/api/storage/upload", buf.Bytes(), ct, true)
	if code != http.StatusCreated {
		t.Fatalf("multipart = %d %s", code, body)
	}
	meta, err := storage.StatMeta(t.Context(), m.MustDisk("local"), "up/hello.txt")
	if err != nil || meta.Size != 8 || meta.ContentType != "text/plain" {
		t.Fatalf("stored = %+v %v", meta, err)
	}

	code, body = s.raw(http.MethodPost, "/api/storage/upload?disk=scratch&key=raw.json&content_type=application/json", []byte(`{"a":1}`), "application/octet-stream", true)
	if code != http.StatusCreated {
		t.Fatalf("raw = %d %s", code, body)
	}
	meta, err = storage.StatMeta(t.Context(), m.MustDisk("scratch"), "raw.json")
	if err != nil || meta.ContentType != "application/json" {
		t.Fatalf("raw stored = %+v %v", meta, err)
	}

	bad, bct := multipartBody(t, [][2]string{{"key", "../escape"}}, "x", "", "x")
	if code, _ := s.raw(http.MethodPost, "/api/storage/upload", bad.Bytes(), bct, true); code != 400 {
		t.Fatalf("bad key = %d", code)
	}
	bad, bct = multipartBody(t, [][2]string{{"key", "k"}, {"visibility", "secret"}}, "x", "", "x")
	if code, _ := s.raw(http.MethodPost, "/api/storage/upload", bad.Bytes(), bct, true); code != 400 {
		t.Fatalf("bad visibility = %d", code)
	}
	bad, bct = multipartBody(t, [][2]string{{"key", "k"}, {"disk", "nope"}}, "x", "", "x")
	if code, _ := s.raw(http.MethodPost, "/api/storage/upload", bad.Bytes(), bct, true); code != 404 {
		t.Fatalf("bad disk = %d", code)
	}
	if code, _ := s.raw(http.MethodPost, "/api/storage/upload?key=k", nil, "", true); code != http.StatusCreated {
		t.Fatalf("empty object = %d", code)
	}
}

func TestDashStorageUploadTooLarge(t *testing.T) {
	s, m := newStorageDash(t)
	big := bytes.Repeat([]byte("a"), storageUploadLimit+1)
	if code, _ := s.raw(http.MethodPost, "/api/storage/upload?key=big.bin", big, "application/octet-stream", true); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("raw big = %d", code)
	}
	buf, ct := multipartBody(t, [][2]string{{"key", "big2.bin"}}, "big2.bin", "", string(big))
	if code, _ := s.raw(http.MethodPost, "/api/storage/upload", buf.Bytes(), ct, true); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("multipart big = %d", code)
	}
	for _, k := range []string{"big.bin", "big2.bin"} {
		if _, err := m.MustDisk("local").Stat(t.Context(), k); err == nil {
			t.Fatalf("%s was kept", k)
		}
	}
}

func TestDashStorageSign(t *testing.T) {
	s, m := newStorageDash(t)
	putObj(t, m, "local", "doc.txt", "text/plain", "doc")
	putObj(t, m, "scratch", "m.txt", "text/plain", "m")

	var out struct {
		URL        string `json:"url"`
		Method     string `json:"method"`
		TTLSeconds int64  `json:"ttl_seconds"`
	}
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"disk": "local", "key": "doc.txt", "ttl_seconds": 60}, 200, &out)
	if !strings.HasPrefix(out.URL, "http://localhost:3000/_fletch/storage/doc.txt?") || !strings.Contains(out.URL, "sig=") || out.TTLSeconds != 60 || out.Method != "GET" {
		t.Fatalf("sign = %+v", out)
	}
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"key": "doc.txt", "method": "PUT", "content_type": "text/plain"}, 200, &out)
	if out.Method != "PUT" || !strings.Contains(out.URL, "sig=") || out.TTLSeconds != 900 {
		t.Fatalf("put sign = %+v", out)
	}

	var e struct {
		Error string `json:"error"`
	}
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"disk": "scratch", "key": "m.txt"}, 400, &e)
	if !strings.Contains(e.Error, "does not support signed URLs") {
		t.Fatalf("unsupported = %q", e.Error)
	}
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"disk": "local", "key": "gone.txt"}, 404, nil)
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"disk": "local", "key": "../x"}, 400, nil)
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"disk": "local", "key": "doc.txt", "ttl_seconds": -1}, 400, nil)
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"disk": "local", "key": "doc.txt", "ttl_seconds": 99999999}, 400, nil)
	s.json(http.MethodPost, "/api/storage/sign", map[string]any{"disk": "local", "key": "doc.txt", "method": "DELETE"}, 400, nil)
}

func TestDashStorageDelete(t *testing.T) {
	s, m := newStorageDash(t)
	putObj(t, m, "local", "d/x.txt", "text/plain", "x")
	s.json(http.MethodDelete, "/api/storage/object?disk=local&key=d/x.txt", nil, 200, nil)
	if _, err := m.MustDisk("local").Stat(t.Context(), "d/x.txt"); err == nil {
		t.Fatal("still there")
	}
	s.json(http.MethodDelete, "/api/storage/object?disk=local&key=d/x.txt", nil, 404, nil)
	s.json(http.MethodDelete, "/api/storage/object?disk=local&key=../x", nil, 400, nil)
	s.json(http.MethodDelete, "/api/storage/object?disk=nope&key=x", nil, 404, nil)
}

func TestDashStorageMutationsNeedCSRF(t *testing.T) {
	s, m := newStorageDash(t)
	putObj(t, m, "local", "keep.txt", "text/plain", "keep")
	reqs := []struct{ method, path, body string }{
		{http.MethodPost, "/api/storage/upload?key=new.txt", "x"},
		{http.MethodPost, "/api/storage/sign", `{"key":"keep.txt"}`},
		{http.MethodDelete, "/api/storage/object?key=keep.txt", ""},
	}
	cases := map[string]http.Header{
		"no token":      {"Origin": {s.url}},
		"wrong token":   {csrfHeader: {"nope"}, "Origin": {s.url}},
		"cross origin":  {csrfHeader: {s.csrf}, "Origin": {"https://evil.example"}},
		"cross site":    {csrfHeader: {s.csrf}, "Sec-Fetch-Site": {"cross-site"}},
		"same-site too": {csrfHeader: {s.csrf}, "Sec-Fetch-Site": {"same-site"}},
	}
	for _, r := range reqs {
		for name, h := range cases {
			var body any
			if r.body != "" && strings.HasPrefix(r.body, "{") {
				body = map[string]string{"key": "keep.txt"}
			}
			code, _, _ := s.do(r.method, r.path, body, h)
			if code != http.StatusForbidden {
				t.Errorf("%s %s (%s) = %d, want 403", r.method, r.path, name, code)
			}
		}
	}
	if _, err := m.MustDisk("local").Stat(t.Context(), "keep.txt"); err != nil {
		t.Fatalf("keep.txt gone: %v", err)
	}
	if _, err := m.MustDisk("local").Stat(t.Context(), "new.txt"); err == nil {
		t.Fatal("new.txt was written without CSRF")
	}
}

func TestDashStorageReadsAreGETOnly(t *testing.T) {
	s, _ := newStorageDash(t)
	for _, p := range []string{"/api/storage/disks", "/api/storage/objects"} {
		if code, _, _ := s.do(http.MethodPost, p, nil, nil); code != http.StatusMethodNotAllowed {
			t.Errorf("POST %s = %d", p, code)
		}
	}
}
