package assets

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"testing/fstest"
)

func testResolver(opts ...Option) *FSResolver {
	fsys := fstest.MapFS{
		"app.5f2c9e1a.css":    {Data: []byte("body{}")},
		"app.5f2c9e1a.css.br": {Data: []byte("BR-BYTES")},
		"app.5f2c9e1a.css.gz": {Data: []byte("GZ-BYTES")},
		"logo.0a1b2c3d.svg":   {Data: []byte("<svg/>")},
		"only.11111111.js.gz": {Data: []byte("GZ-ONLY")},
		"only.11111111.js":    {Data: []byte("plain-js")},
		"secret.txt":          {Data: []byte("not in manifest")},
	}
	m := Manifest{
		Built: "2026-12-01T19:02:11Z",
		Entries: map[string]Asset{
			"app.css":  {Logical: "app.css", URL: "/assets/app.5f2c9e1a.css", Integrity: "sha384-AAA", ContentType: "text/css; charset=utf-8"},
			"logo.svg": {Logical: "logo.svg", URL: "/assets/logo.0a1b2c3d.svg", Integrity: "sha384-BBB", ContentType: "image/svg+xml"},
			"only.js":  {Logical: "only.js", URL: "/assets/only.11111111.js", Integrity: "sha384-CCC"},
		},
	}
	return NewFSResolver(fsys, m, opts...)
}

func get(h http.Handler, target, acceptEncoding string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("GET", target, nil)
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestResolve(t *testing.T) {
	r := testResolver()
	got, err := r.Resolve(context.Background(), "app.css")
	if err != nil {
		t.Fatal(err)
	}
	want := Asset{Logical: "app.css", URL: "/assets/app.5f2c9e1a.css", Integrity: "sha384-AAA", ContentType: "text/css; charset=utf-8"}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	_, err = r.Resolve(context.Background(), "missing.css")
	if !errors.Is(err, ErrUnknownAsset) {
		t.Fatalf("err = %v, want ErrUnknownAsset", err)
	}
}

func TestWithCDN(t *testing.T) {
	r := testResolver(WithCDN("https://cdn.example.com/"))
	got, err := r.Resolve(context.Background(), "app.css")
	if err != nil {
		t.Fatal(err)
	}
	if got.URL != "https://cdn.example.com/assets/app.5f2c9e1a.css" {
		t.Fatalf("URL = %q", got.URL)
	}
	if rec := get(r.Handler(), "/assets/app.5f2c9e1a.css", ""); rec.Code != 200 {
		t.Fatalf("origin handler status = %d", rec.Code)
	}
	if r.Describe().CDN != "https://cdn.example.com" {
		t.Fatalf("Describe().CDN = %q", r.Describe().CDN)
	}
}

func TestHandlerEncodingSelection(t *testing.T) {
	h := testResolver().Handler()
	tests := []struct {
		name, target, accept, body, encoding string
	}{
		{"identity", "/assets/app.5f2c9e1a.css", "", "body{}", ""},
		{"br preferred", "/assets/app.5f2c9e1a.css", "gzip, br", "BR-BYTES", "br"},
		{"gzip only", "/assets/app.5f2c9e1a.css", "gzip", "GZ-BYTES", "gzip"},
		{"br refused by q=0", "/assets/app.5f2c9e1a.css", "br;q=0, gzip", "GZ-BYTES", "gzip"},
		{"deflate unsupported", "/assets/app.5f2c9e1a.css", "deflate", "body{}", ""},
		{"no sibling falls back", "/assets/logo.0a1b2c3d.svg", "br, gzip", "<svg/>", ""},
		{"gz sibling only", "/assets/only.11111111.js", "br, gzip", "GZ-ONLY", "gzip"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := get(h, tt.target, tt.accept)
			if rec.Code != 200 {
				t.Fatalf("status = %d", rec.Code)
			}
			if rec.Body.String() != tt.body {
				t.Fatalf("body = %q, want %q", rec.Body.String(), tt.body)
			}
			if got := rec.Header().Get("Content-Encoding"); got != tt.encoding {
				t.Fatalf("Content-Encoding = %q, want %q", got, tt.encoding)
			}
			if rec.Header().Get("Vary") != "Accept-Encoding" {
				t.Fatalf("Vary = %q", rec.Header().Get("Vary"))
			}
		})
	}
}

func TestHandlerHeaders(t *testing.T) {
	h := testResolver().Handler()
	rec := get(h, "/assets/app.5f2c9e1a.css", "br")
	if got := rec.Header().Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("Cache-Control = %q", got)
	}
	etagBr := rec.Header().Get("ETag")
	if etagBr == "" || etagBr == get(h, "/assets/app.5f2c9e1a.css", "").Header().Get("ETag") {
		t.Fatalf("ETag must differ per encoding, got %q", etagBr)
	}

	req := httptest.NewRequest("GET", "/assets/app.5f2c9e1a.css", nil)
	req.Header.Set("Accept-Encoding", "br")
	req.Header.Set("If-None-Match", etagBr)
	cond := httptest.NewRecorder()
	h.ServeHTTP(cond, req)
	if cond.Code != http.StatusNotModified {
		t.Fatalf("conditional status = %d", cond.Code)
	}
}

func TestHandlerRejects(t *testing.T) {
	h := testResolver().Handler()
	for _, target := range []string{
		"/assets/secret.txt",
		"/assets/app.5f2c9e1a.css.br",
		"/assets/../secret.txt",
		"/assets/",
		"/other/app.5f2c9e1a.css",
	} {
		if rec := get(h, target, "br"); rec.Code != http.StatusNotFound {
			t.Errorf("%s: status = %d, want 404", target, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/assets/app.5f2c9e1a.css", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d", rec.Code)
	}
}

func TestHandlerHead(t *testing.T) {
	req := httptest.NewRequest("HEAD", "/assets/app.5f2c9e1a.css", nil)
	rec := httptest.NewRecorder()
	testResolver().Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Body.Len() != 0 {
		t.Fatalf("HEAD status %d body %q", rec.Code, rec.Body.String())
	}
}

func TestHandlerGzipRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte("hello assets"))
	zw.Close()
	fsys := fstest.MapFS{
		"x.deadbeef.txt":    {Data: []byte("hello assets")},
		"x.deadbeef.txt.gz": {Data: buf.Bytes()},
	}
	r := NewFSResolver(fsys, Manifest{Entries: map[string]Asset{
		"x.txt": {Logical: "x.txt", URL: "/assets/x.deadbeef.txt"},
	}})
	rec := get(r.Handler(), "/assets/x.deadbeef.txt", "gzip")
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(zr)
	if string(out) != "hello assets" {
		t.Fatalf("decoded = %q", out)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type from extension = %q", ct)
	}
}

func TestDescribe(t *testing.T) {
	got := testResolver().Describe()
	want := Description{
		Provider:        "assets.default",
		Precompress:     []string{"br", "gz"},
		SRI:             "sha384",
		ManifestEntries: 3,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	empty := NewFSResolver(fstest.MapFS{}, Manifest{}).Describe()
	if empty.ManifestEntries != 0 || empty.SRI != "" {
		t.Fatalf("empty manifest: %+v", empty)
	}
}

func TestAccepts(t *testing.T) {
	tests := []struct {
		header, coding string
		want           bool
	}{
		{"", "br", false},
		{"br", "br", true},
		{"gzip, BR", "br", true},
		{"br;q=0", "br", false},
		{"br; q=0.5", "br", true},
		{"gzip;q=1.0, br;q=0.0", "br", false},
		{"identity", "gzip", false},
	}
	for _, tt := range tests {
		if got := accepts(tt.header, tt.coding); got != tt.want {
			t.Errorf("accepts(%q, %q) = %v", tt.header, tt.coding, got)
		}
	}
}

func TestDescribeRedactsCDNSecrets(t *testing.T) {
	for raw, want := range map[string]string{
		"https://cdn.example.com/":                        "https://cdn.example.com",
		"https://key:s3cret@cdn.example.com/app":          "https://cdn.example.com/app",
		"https://cdn.example.com/app?token=s3cret#s3cret": "https://cdn.example.com/app",
		"//key:s3cret@cdn.example.com":                    "//cdn.example.com",
		"key:s3cret@cdn.example.com":                      "[redacted]",
		"https://cdn.example.com/%zz?token=s3cret":        "[redacted]",
	} {
		got := testResolver(WithCDN(raw)).Describe().CDN
		if got != want {
			t.Errorf("WithCDN(%q): Describe().CDN = %q, want %q", raw, got, want)
		}
	}
}
