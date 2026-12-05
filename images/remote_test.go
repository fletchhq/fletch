package images

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestRemoteSourceFetchAndRedirects(t *testing.T) {
	var other *httptest.Server
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.png":
			_, _ = w.Write([]byte("image"))
		case "/away":
			http.Redirect(w, r, other.URL+"/a.png", http.StatusFound)
		case "/plain":
			http.Redirect(w, r, "http://"+r.Host+"/a.png", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	other = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("other")) }))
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

		"100.64.0.1": false, "100.127.255.254": false, "100.128.0.1": true, "100.63.255.255": true,
		"0.1.2.3": false, "192.0.0.8": false, "192.0.2.10": false, "198.18.0.1": false, "198.51.100.7": false,
		"203.0.113.9": false, "224.0.0.1": false, "240.0.0.1": false, "255.255.255.255": false,
		"::": false, "fd12:3456::1": false, "fec0::1": false, "ff02::1": false, "2001:db8::1": false,
		"2001::1": false, "100::1": false,
		"::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "::ffff:8.8.8.8": true, "::127.0.0.1": false,
		"64:ff9b::7f00:1": false, "64:ff9b::a9fe:a9fe": false, "64:ff9b::808:808": true, "64:ff9b:1::1": false,
		"2002:7f00:1::1": false, "2002:a9fe:a9fe::1": false, "2002:808:808::1": true,
	} {
		if got := publicOnly(net.ParseIP(addr)); got != want {
			t.Errorf("publicOnly(%s) = %v, want %v", addr, got, want)
		}
	}
	if publicOnly(nil) {
		t.Error("publicOnly(nil) = true")
	}
}

func TestRemoteOriginMatching(t *testing.T) {
	src := newRemoteSource([]string{"https://Images.Example.com/", "https://cdn.example.com:8443", "http://plain.example.com", "not a url"}, publicOnly)
	for raw, ok := range map[string]bool{
		"https://images.example.com/a.png":     true,
		"https://IMAGES.example.com/a.png":     true,
		"https://images.example.com:443/a.png": true,
		"https://cdn.example.com:8443/a.png":   true,

		"https://cdn.example.com/a.png":           false,
		"https://images.example.com:8443/a.png":   false,
		"https://images.example.com.evil.com/x":   false,
		"https://evil.com/images.example.com/x":   false,
		"https://images.example.com@evil.com/x":   false,
		"https://user:pw@images.example.com/x":    false,
		"http://images.example.com/a.png":         false,
		"http://plain.example.com/a.png":          false,
		"https://plain.example.com/a.png":         false,
		"ftp://images.example.com/a.png":          false,
		"//images.example.com/a.png":              false,
		"https:///a.png":                          false,
		"file:///etc/passwd":                      false,
		"https://images.example.com./a.png":       false,
		"https://127.0.0.1/latest/meta-data":      false,
		"https://[::ffff:169.254.169.254]/latest": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		err = src.check(u)
		if ok && err != nil {
			t.Errorf("%s: refused: %v", raw, err)
		}
		if !ok && !errors.Is(err, ErrForbiddenOrigin) {
			t.Errorf("%s: err = %v, want ErrForbiddenOrigin", raw, err)
		}
	}
}

// tlsPair is two TLS servers whose certificates the returned source trusts,
// with every IP allowed so loopback test servers are reachable.
func tlsPair(t *testing.T, h1, h2 http.HandlerFunc, allowSecond bool) (*remoteSource, *httptest.Server, *httptest.Server) {
	t.Helper()
	a := httptest.NewTLSServer(h1)
	t.Cleanup(a.Close)
	b := httptest.NewTLSServer(h2)
	t.Cleanup(b.Close)
	origins := []string{a.URL}
	if allowSecond {
		origins = append(origins, b.URL)
	}
	src := newRemoteSource(origins, func(net.IP) bool { return true })
	src.client.Transport.(*http.Transport).TLSClientConfig = a.Client().Transport.(*http.Transport).TLSClientConfig
	return src, a, b
}

func TestRemoteRedirectEveryHopChecked(t *testing.T) {
	var a, b *httptest.Server
	var offListHits atomic.Int32
	hA := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("A"))
		case "/self":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/via-b":
			http.Redirect(w, r, b.URL+"/back-to-a", http.StatusFound)
		case "/creds":
			http.Redirect(w, r, "https://u:p@"+r.Host+"/ok", http.StatusFound)
		case "/meta":
			http.Redirect(w, r, "https://169.254.169.254/latest/meta-data", http.StatusFound)
		case "/scheme":
			http.Redirect(w, r, "file:///etc/passwd", http.StatusFound)
		}
	}
	hB := func(w http.ResponseWriter, r *http.Request) {
		offListHits.Add(1)
		http.Redirect(w, r, a.URL+"/ok", http.StatusFound)
	}
	src, a, b := tlsPair(t, hA, hB, false)
	ctx := context.Background()

	rc, err := src.Open(ctx, a.URL+"/self")
	if err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	rc.Close()
	for _, path := range []string{"/via-b", "/creds", "/meta", "/scheme"} {
		if _, err := src.Open(ctx, a.URL+path); !errors.Is(err, ErrForbiddenOrigin) {
			t.Errorf("%s: err = %v, want ErrForbiddenOrigin", path, err)
		}
	}
	if n := offListHits.Load(); n != 0 {
		t.Errorf("an off-list redirect target was contacted %d times", n)
	}
}

func TestRemoteRedirectLimit(t *testing.T) {
	h := func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		if n == 0 {
			_, _ = w.Write([]byte("done"))
			return
		}
		http.Redirect(w, r, "/"+strconv.Itoa(n-1), http.StatusFound)
	}
	src, a, _ := tlsPair(t, h, h, false)
	rc, err := src.Open(context.Background(), a.URL+"/"+strconv.Itoa(maxRemoteRedirects))
	if err != nil {
		t.Fatalf("%d redirects: %v", maxRemoteRedirects, err)
	}
	rc.Close()
	if _, err := src.Open(context.Background(), a.URL+"/"+strconv.Itoa(maxRemoteRedirects+1)); !errors.Is(err, ErrForbiddenOrigin) {
		t.Fatalf("%d redirects: err = %v, want ErrForbiddenOrigin", maxRemoteRedirects+1, err)
	}
}

// The allowlist names a host; the dial-time check still refuses it when it
// resolves to loopback, which is what a rebinding DNS answer looks like.
func TestRemoteDialTimeAddressCheck(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("internal"))
	}))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	byName := "https://localhost:" + port
	src := RemoteSource(byName, srv.URL).(*remoteSource)
	src.client.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig
	for _, target := range []string{byName + "/a.png", srv.URL + "/a.png"} {
		if _, err := src.Open(context.Background(), target); !errors.Is(err, ErrForbiddenOrigin) {
			t.Errorf("%s: err = %v, want ErrForbiddenOrigin", target, err)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("internal server was reached %d times", n)
	}

	var seen []string
	allowNone := newRemoteSource([]string{srv.URL}, func(ip net.IP) bool { seen = append(seen, ip.String()); return false })
	if _, err := allowNone.Open(context.Background(), srv.URL+"/a.png"); !errors.Is(err, ErrForbiddenOrigin) {
		t.Fatalf("err = %v", err)
	}
	if len(seen) == 0 || seen[0] != "127.0.0.1" {
		t.Errorf("address check saw %v, want the resolved 127.0.0.1", seen)
	}
}

func TestRemoteByteCap(t *testing.T) {
	body := strings.Repeat("x", 2048)
	h := func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/declared":
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			_, _ = io.WriteString(w, body)
		case "/chunked":
			_, _ = io.WriteString(w, body[:512])
			w.(http.Flusher).Flush()
			_, _ = io.WriteString(w, body[512:])
		case "/small":
			_, _ = io.WriteString(w, body[:1024])
		}
	}
	src, a, _ := tlsPair(t, h, h, false)
	src.maxBytes = 1024
	ctx := context.Background()

	if _, err := src.Open(ctx, a.URL+"/declared"); !errors.Is(err, ErrTooLarge) {
		t.Errorf("declared length over cap: err = %v, want ErrTooLarge", err)
	}
	rc, err := src.Open(ctx, a.URL+"/chunked")
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	rc.Close()
	if !errors.Is(err, ErrTooLarge) || int64(len(b)) > src.maxBytes+1 {
		t.Errorf("chunked body over cap: read %d bytes, err = %v", len(b), err)
	}
	rc, err = src.Open(ctx, a.URL+"/small")
	if err != nil {
		t.Fatal(err)
	}
	b, err = io.ReadAll(rc)
	rc.Close()
	if err != nil || len(b) != 1024 {
		t.Errorf("body at the cap: %d bytes, err = %v", len(b), err)
	}
}

func TestRemoteTimeouts(t *testing.T) {
	release := make(chan struct{})
	h := func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}
	src, a, _ := tlsPair(t, h, h, false)
	defer close(release)
	if src.client.Timeout != defaultRemoteTimeout || src.client.Transport.(*http.Transport).ResponseHeaderTimeout != defaultRemoteTimeout {
		t.Fatalf("timeouts = %v / %v", src.client.Timeout, src.client.Transport.(*http.Transport).ResponseHeaderTimeout)
	}
	src.client.Timeout = 100 * time.Millisecond
	start := time.Now()
	_, err := src.Open(context.Background(), a.URL+"/slow")
	if err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("slow origin: err = %v after %v", err, time.Since(start))
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Errorf("slow origin: err = %v, want a timeout", err)
	}
}

func TestRemoteSourceNoProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	src := RemoteSource("https://images.example.com").(*remoteSource)
	if src.client.Transport.(*http.Transport).Proxy != nil {
		t.Fatal("remote source honors proxy settings, which bypass the address check")
	}
}
