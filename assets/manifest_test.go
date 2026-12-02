package assets

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestReadManifestServes(t *testing.T) {
	fsys := fstest.MapFS{
		"manifest.json":       {Data: []byte(`{"entries":{"app.css":{"url":"/assets/app.5f2c9e1a.css","integrity":"sha384-AAA"}},"built":"2026-12-01T19:02:11Z"}`)},
		"app.5f2c9e1a.css":    {Data: []byte("body{}")},
		"app.5f2c9e1a.css.br": {Data: []byte("BR")},
	}
	m, err := ReadManifest(fsys)
	if err != nil {
		t.Fatal(err)
	}
	r := NewFSResolver(fsys, m)
	a, err := r.Resolve(context.Background(), "app.css")
	if err != nil || a.Logical != "app.css" || a.URL != "/assets/app.5f2c9e1a.css" {
		t.Fatalf("Resolve = %+v, %v", a, err)
	}
	rec := get(r.Handler(), "/assets/app.5f2c9e1a.css", "br")
	if rec.Code != 200 || rec.Body.String() != "BR" || rec.Header().Get("Content-Type") != "text/css; charset=utf-8" {
		t.Fatalf("served %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	if rec := get(r.Handler(), "/assets/manifest.json", ""); rec.Code != 404 {
		t.Fatalf("manifest.json itself served: %d", rec.Code)
	}
}

func TestReadManifestErrors(t *testing.T) {
	if _, err := ReadManifest(fstest.MapFS{}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing: %v", err)
	}
	if _, err := ReadManifest(fstest.MapFS{"manifest.json": {Data: []byte("{")}}); err == nil {
		t.Fatal("bad JSON accepted")
	}
}
