package devtls

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRegistry(t *testing.T) {
	r := NewRegistry(t.TempDir(), "test")
	if sites, err := r.List(); err != nil || len(sites) != 0 {
		t.Fatalf("empty registry = %v, %v", sites, err)
	}
	s, err := r.Link(Site{Name: "Shop", Dir: "/src/shop", AppAddr: "127.0.0.1:3000", DashAddr: "127.0.0.1:4000", TLS: true})
	if err != nil || s.Host != "shop.test" {
		t.Fatalf("Link = %+v, %v", s, err)
	}
	_, _ = r.Link(Site{Name: "blog", AppAddr: "localhost:3001"})
	_, _ = r.Link(Site{Name: "shop", AppAddr: "127.0.0.1:3005"})
	sites, _ := NewRegistry(r.Path[:len(r.Path)-len("/sites.json")], "test").List()
	if len(sites) != 2 || sites[0].Name != "blog" || sites[1].AppAddr != "127.0.0.1:3005" {
		t.Errorf("sites = %+v", sites)
	}
	for host, want := range map[string]Target{"shop.test": TargetApp, "SHOP.test:443": TargetApp, "blog.test.": TargetApp, "dashboard.blog.test": "", "other.test": "", "shop.localhost": ""} {
		_, got, ok := r.Lookup(host)
		if got != want || ok != (want != "") {
			t.Errorf("Lookup(%s) = %q %v, want %q", host, got, ok, want)
		}
	}
	for _, bad := range []Site{{Name: "a.b", AppAddr: "127.0.0.1:1"}, {Name: "dashboard", AppAddr: "127.0.0.1:1"}, {Name: "x", AppAddr: "10.0.0.5:80"}, {Name: "x", AppAddr: "127.0.0.1:1", DashAddr: "example.com:80"}, {Name: "x"}} {
		if _, err := r.Link(bad); err == nil {
			t.Errorf("Link(%+v) succeeded", bad)
		}
	}
	if ok, err := r.Unlink("blog"); !ok || err != nil {
		t.Errorf("Unlink = %v, %v", ok, err)
	}
	if ok, _ := r.Unlink("blog"); ok {
		t.Error("second Unlink found the site")
	}
}

func TestLookupSubdomainFallback(t *testing.T) {
	sites := []Site{
		{Name: "shop", Host: "shop.test", AppAddr: "127.0.0.1:3000", DashAddr: "127.0.0.1:4000"},
		{Name: "eu", Host: "eu.shop.test", AppAddr: "127.0.0.1:3001"},
		{Name: "blog", Host: "blog.test", AppAddr: "127.0.0.1:3002"},
	}
	tests := []struct {
		host   string
		want   string
		target Target
	}{
		{"shop.test", "shop", TargetApp},
		{"tenant.shop.test", "shop", TargetApp},
		{"A.B.Shop.test:8443", "shop", TargetApp},
		{"tenant.shop.test.", "shop", TargetApp},
		{"eu.shop.test", "eu", TargetApp},
		{"tenant.eu.shop.test", "eu", TargetApp},
		{"x.blog.test", "blog", TargetApp},
		{"dashboard.shop.test", "shop", TargetDashboard},
		{"dashboard.blog.test", "", ""},
		{"dashboard.tenant.shop.test", "", ""},
		{"tenant.other.test", "", ""},
		{"shop.localhost", "", ""},
		{"test", "", ""},
		{"notshop.test", "", ""},
		{"tenant.notshop.test", "", ""},
	}
	for _, tt := range tests {
		site, target, ok := lookup(sites, tt.host)
		if site.Name != tt.want || target != tt.target || ok != (tt.want != "") {
			t.Errorf("lookup(%q) = %q %q %v, want %q %q", tt.host, site.Name, target, ok, tt.want, tt.target)
		}
	}
}

// backend is an app or dashboard behind the proxy: it echoes what it saw,
// streams /events, and upgrades /ws to an echo protocol.
func backend(t *testing.T, name string) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/events":
			w.Header().Set("Content-Type", "text/event-stream")
			for i := range 2 {
				fmt.Fprintf(w, "data: %d\n\n", i)
				http.NewResponseController(w).Flush()
				time.Sleep(400 * time.Millisecond)
			}
		case "/ws":
			if r.Header.Get("Upgrade") != "websocket" {
				http.Error(w, "upgrade required", http.StatusUpgradeRequired)
				return
			}
			conn, rw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
			rw.Flush()
			line, _ := rw.ReadString('\n')
			_, _ = rw.WriteString(name + " echo " + line)
			rw.Flush()
		default:
			fmt.Fprintf(w, "%s host=%s xfh=%s xfp=%s path=%s", name, r.Host, r.Header.Get("X-Forwarded-Host"), r.Header.Get("X-Forwarded-Proto"), r.URL.RequestURI())
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestProxy(t *testing.T) {
	dir := t.TempDir()
	store := NewStore(dir)
	reg := NewRegistry(dir, "test")
	app, dash := backend(t, "app"), backend(t, "dash")
	_, _ = reg.Link(Site{Name: "shop", AppAddr: app.Listener.Addr().String(), DashAddr: dash.Listener.Addr().String(), TLS: true})
	_, _ = reg.Link(Site{Name: "down", AppAddr: "127.0.0.1:1"})

	p := &ProxyServer{Store: store, Sites: reg, HTTPAddr: "127.0.0.1:0", HTTPSAddr: "127.0.0.1:0", DNSAddr: "127.0.0.1:0"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addrs, err := p.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if addrs.DNS == nil {
		t.Fatal("no DNS listener")
	}
	_, httpsPort, _ := net.SplitHostPort(addrs.HTTPS.String())
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: caPool(t, store)},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, _ := net.SplitHostPort(addr)
			target := addrs.HTTPS.String()
			if port != httpsPort {
				target = addrs.HTTP.String()
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
	}
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(u string) (int, string, http.Header) {
		t.Helper()
		resp, err := client.Get(u)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b), resp.Header
	}
	base := "https://shop.test:" + httpsPort
	if code, body, _ := get(base + "/orders?id=7"); code != 200 || body != "app host=shop.test:"+httpsPort+" xfh=shop.test:"+httpsPort+" xfp=https path=/orders?id=7" {
		t.Errorf("app = %d %q", code, body)
	}
	for _, host := range []string{"tenant.shop.test", "a.b.shop.test"} {
		want := "app host=" + host + ":" + httpsPort + " xfh=" + host + ":" + httpsPort + " xfp=https path=/x"
		if code, body, _ := get("https://" + host + ":" + httpsPort + "/x"); code != 200 || body != want {
			t.Errorf("subdomain %s = %d %q, want %q", host, code, body, want)
		}
	}
	if code, _, _ := get("https://tenant.other.test:" + httpsPort + "/"); code != 404 {
		t.Errorf("subdomain of an unlinked host = %d", code)
	}
	if code, body, _ := get("https://dashboard.shop.test:" + httpsPort + "/api/overview"); code != 200 || !strings.HasPrefix(body, "dash host="+dash.Listener.Addr().String()+" xfh=dashboard.shop.test:"+httpsPort) {
		t.Errorf("dashboard = %d %q", code, body)
	}
	if code, body, _ := get("https://other.test:" + httpsPort + "/"); code != 404 || !strings.Contains(body, "shop.test") {
		t.Errorf("unlinked host = %d %q", code, body)
	}
	if code, body, _ := get("https://down.test:" + httpsPort + "/"); code != 502 || !strings.Contains(body, "down.test is not running") {
		t.Errorf("stopped app = %d %q", code, body)
	}
	_, httpPort, _ := net.SplitHostPort(addrs.HTTP.String())
	if code, _, h := get("http://shop.test:" + httpPort + "/cart?x=1"); code != http.StatusPermanentRedirect || h.Get("Location") != base+"/cart?x=1" {
		t.Errorf("redirect = %d %q", code, h.Get("Location"))
	}

	resp, err := client.Get(base + "/events")
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(resp.Body).ReadString('\n')
		first <- line
	}()
	select {
	case line := <-first:
		if line != "data: 0\n" {
			t.Errorf("first SSE line %q", line)
		}
	case <-time.After(300 * time.Millisecond):
		t.Error("the first event was buffered until the stream ended")
	}
	resp.Body.Close()

	conn, err := tls.Dial("tcp", addrs.HTTPS.String(), &tls.Config{RootCAs: caPool(t, store), ServerName: "shop.test", NextProtos: []string{"http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprintf(conn, "GET /ws HTTP/1.1\r\nHost: shop.test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
	br := bufio.NewReader(conn)
	status, _ := br.ReadString('\n')
	if !strings.Contains(status, "101") {
		t.Fatalf("upgrade status %q", status)
	}
	for line, _ := br.ReadString('\n'); line != "\r\n"; line, _ = br.ReadString('\n') {
	}
	fmt.Fprintf(conn, "ping\n")
	if line, _ := br.ReadString('\n'); line != "app echo ping\n" {
		t.Errorf("websocket echo %q", line)
	}

	if _, err := tls.Dial("tcp", addrs.HTTPS.String(), &tls.Config{RootCAs: caPool(t, store), ServerName: "example.com"}); err == nil {
		t.Error("the proxy minted a certificate outside its TLD")
	}
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := net.Dial("tcp", addrs.HTTPS.String()); err != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the proxy still listens after ctx ended")
}

func TestProxyDashboardLoopbackPeersOnly(t *testing.T) {
	reg := NewRegistry(t.TempDir(), "test")
	app, dash := backend(t, "app"), backend(t, "dash")
	_, _ = reg.Link(Site{Name: "shop", AppAddr: app.Listener.Addr().String(), DashAddr: dash.Listener.Addr().String()})
	h := (&ProxyServer{Sites: reg}).Handler()
	for _, tc := range []struct {
		host, remote string
		want         int
	}{
		{"dashboard.shop.test", "192.168.1.20:51000", http.StatusForbidden},
		{"dashboard.shop.test", "[2001:db8::1]:51000", http.StatusForbidden},
		{"dashboard.shop.test", "garbage", http.StatusForbidden},
		{"dashboard.shop.test", "127.0.0.1:51000", http.StatusOK},
		{"dashboard.shop.test", "[::1]:51000", http.StatusOK},
		{"shop.test", "192.168.1.20:51000", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "https://"+tc.host+"/api/overview", nil)
		req.RemoteAddr = tc.remote
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s from %s = %d, want %d: %s", tc.host, tc.remote, rec.Code, tc.want, rec.Body)
		}
	}
}
