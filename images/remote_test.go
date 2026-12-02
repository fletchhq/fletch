package images

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRemoteSourceFetchAndRedirects(t *testing.T) {
	var other *httptest.Server
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.png":
			w.Write([]byte("image"))
		case "/away":
			http.Redirect(w, r, other.URL+"/a.png", http.StatusFound)
		case "/plain":
			http.Redirect(w, r, "http://"+r.Host+"/a.png", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	other = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("other")) }))
	defer other.Close()

	src := newRemoteSource([]string{srv.URL}, func(net.IP) bool { return true })
	src.client.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	ctx := context.Background()

	rc, err := src.Open(ctx, srv.URL+"/a.png")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	rc.Close()
	if string(b) != "image" {
		t.Fatalf("body = %q", b)
	}
	if _, err := src.Open(ctx, srv.URL+"/missing.png"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: err = %v", err)
	}
	for _, path := range []string{"/away", "/plain"} {
		if _, err := src.Open(ctx, srv.URL+path); !errors.Is(err, ErrForbiddenOrigin) {
			t.Errorf("redirect %s: err = %v, want ErrForbiddenOrigin", path, err)
		}
	}
}

func TestPublicOnly(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "192.168.0.1": false, "172.16.0.1": false,
		"169.254.169.254": false, "fe80::1": false, "0.0.0.0": false, "fc00::1": false,
		"8.8.8.8": true, "2606:4700::1111": true,
	} {
		if got := publicOnly(net.ParseIP(addr)); got != want {
			t.Errorf("publicOnly(%s) = %v", addr, got)
		}
	}
}
