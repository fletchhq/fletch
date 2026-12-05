package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func dashOverview(t *testing.T, base string) (int, map[string]string) {
	t.Helper()
	resp, err := http.Get(base + "/api/overview")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return resp.StatusCode, v
}

func TestDevDashboardFollowsTheCurrentBuild(t *testing.T) {
	fb := &fakeBuild{}
	s, ts := newTestDev(t, fb, nil)
	s.publicURL = ts.URL
	s.dashURL = "http://localhost:4000"
	dash := httptest.NewServer(s.dashboardHandler())
	t.Cleanup(dash.Close)

	if code, v := dashOverview(t, dash.URL); code != http.StatusServiceUnavailable || !strings.Contains(v["error"], "not running yet") {
		t.Fatalf("before the first build: %d %v", code, v)
	}
	s.rebuild(t.Context())
	code, v := dashOverview(t, dash.URL)
	if code != 200 || v["version"] != "1" || v["proxy"] != ts.URL {
		t.Fatalf("first build: %d %v", code, v)
	}
	if !loopbackName(v["host"]) {
		t.Errorf("the build's dashboard saw Host %q", v["host"])
	}
	s.rebuild(t.Context())
	if code, v := dashOverview(t, dash.URL); code != 200 || v["version"] != "2" {
		t.Fatalf("after a rebuild the same dashboard URL serves %d %v", code, v)
	}

	req, _ := http.NewRequest(http.MethodGet, dash.URL+"/api/overview", nil)
	req.Host = "rebind.example"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a non-loopback Host got %d", resp.StatusCode)
	}

	resp, err = http.Get(dash.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a path the stub's dashboard lacks: %d", resp.StatusCode)
	}
}

func TestDevNoDashboardTellsTheApp(t *testing.T) {
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.rebuild(t.Context())
	if p := current(s); p == nil || p.dash != nil {
		t.Fatalf("with the dashboard off the build has a dashboard proxy")
	}
	if _, body := get(t, ts.URL+"/env", ""); body != `dashboard="" no_dashboard="1"` {
		t.Errorf("app env: %s", body)
	}
	dash := httptest.NewServer(s.dashboardHandler())
	defer dash.Close()
	if code, _ := dashOverview(t, dash.URL); code != http.StatusServiceUnavailable {
		t.Errorf("dashboard with --no-dashboard: %d", code)
	}
	if code, _ := get(t, dash.URL+"/favicon.ico", ""); code/100 != 2 {
		t.Errorf("favicon while the app is down: %d", code)
	}
	if _, page := get(t, dash.URL+"/", "text/html"); !strings.Contains(page, `rel="icon"`) {
		t.Errorf("the waiting page links no icon, so browsers ask for /favicon.ico:\n%s", page)
	}
}

func TestDevDashboardAddr(t *testing.T) {
	proxy := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 3000}
	for _, tc := range []struct {
		explicit, want string
		err            bool
	}{
		{"", "127.0.0.1:4000", false},
		{":5000", "127.0.0.1:5000", false},
		{"localhost:5000", "localhost:5000", false},
		{"0.0.0.0:5000", "", true},
		{"10.0.0.2:5000", "", true},
	} {
		got, err := devDashboardAddr(tc.explicit, proxy)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("devDashboardAddr(%q) = %q, %v", tc.explicit, got, err)
		}
	}
}

func TestDevBanner(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	sum := &appSummary{App: "shop", Routes: 4, LivePages: 1, Database: "sqlite"}
	sum.Subsystems = map[string]struct {
		Provider string            `json:"provider"`
		Settings map[string]string `json:"settings"`
	}{"quiver": {Provider: "quiver.sqlite"}, "mailer": {Provider: "mail.outbox"}, "pubsub": {Provider: "pubsub.memory"}, "assets": {Provider: "assets.fs"}}
	sum.jobs.Listed, sum.jobs.Handlers = true, []string{"a", "b"}
	sum.inbox = true
	var out bytes.Buffer
	writeDevBanner(&out, "http://localhost:3000", "", "http://localhost:4000", 1500*time.Millisecond, sum, true)
	text := out.String()
	for _, want := range []string{"shop  dev  ready in 1500 ms", "App:        http://localhost:3000", "Dashboard:  http://localhost:4000", "routes    4", "database  sqlite", "quiver.sqlite · 2 handlers · 0 schedules", "dev inbox", "1 page · pubsub.memory", "assets    assets.fs"} {
		if !strings.Contains(text, want) {
			t.Errorf("banner lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "\x1b[") || strings.Contains(text, "127.0.0.1") {
		t.Errorf("piped banner has ANSI escapes or a bare address:\n%q", text)
	}
	out.Reset()
	writeDevBanner(&out, "http://localhost:3000", "", "", time.Second, nil, false)
	if text := out.String(); strings.Contains(text, "Dashboard:") || !strings.Contains(text, "first build failed") {
		t.Errorf("banner of a failed first build without a dashboard:\n%s", text)
	}
}

// TestDevBannerWildcardAddr: fletch dev --addr 0.0.0.0:<port> or
// [::]:<port> prints the localhost URL and the network URL, as serve --dev
// does.
func TestDevBannerWildcardAddr(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	t.Setenv("CLICOLOR_FORCE", "")
	ifaces := func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.IPv4(127, 0, 0, 1)}, &net.IPNet{IP: net.IPv4(192, 168, 1, 20)}}, nil
	}
	for _, addr := range []string{"0.0.0.0:3000", "[::]:3000", ":3000"} {
		app, network := devURLs(addr, ifaces)
		var out bytes.Buffer
		writeDevBanner(&out, app, network, "http://localhost:4000", time.Second, nil, true)
		for _, want := range []string{"App:        http://localhost:3000", "Network:    http://192.168.1.20:3000"} {
			if !strings.Contains(out.String(), want) {
				t.Errorf("%s: banner lacks %q:\n%s", addr, want, out.String())
			}
		}
	}
	app, network := devURLs("127.0.0.1:3000", ifaces)
	var out bytes.Buffer
	writeDevBanner(&out, app, network, "", time.Second, nil, true)
	if app != "http://localhost:3000" || strings.Contains(out.String(), "Network:") {
		t.Errorf("a loopback addr printed a network URL:\n%s", out.String())
	}
}

const dashAppMain = `package main

import (
	"context"
	"net/http"
	"os"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/router"
)

func main() {
	app := fletch.New(fletch.WithRoutes(func(r *router.Router) {
		r.Handle(http.MethodGet, "/hello", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte("hello"))
		}), router.WithName("hello"))
	}))
	if app.HandleInspectFlag(os.Args[1:], os.Stdout) {
		return
	}
	app.Main(context.Background())
}
`

// TestDevServesTheRealDashboard builds a real app under fletch dev and reads
// its dashboard through the stable dashboard port.
func TestDevServesTheRealDashboard(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": dashAppMain})
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.build = newDevBuilder(testLog{t}).build
	s.publicURL = ts.URL
	s.dashURL = "http://localhost:4000"
	dash := httptest.NewServer(s.dashboardHandler())
	t.Cleanup(dash.Close)
	s.rebuild(t.Context())
	if code, body := get(t, ts.URL+"/hello", ""); code != 200 || body != "hello" {
		t.Fatalf("GET /hello through fletch dev: %d %q", code, body)
	}
	sum, ok := s.readAppSummary(t.Context(), 5*time.Second)
	if !ok || sum.Routes == 0 || sum.Subsystems["quiver"].Provider == "" || !sum.inbox {
		t.Fatalf("summary %+v, %v", sum, ok)
	}
	var routes []struct {
		Path, Link string
	}
	resp, err := http.Get(dash.URL + "/api/routes")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.NewDecoder(resp.Body).Decode(&routes); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	resp.Body.Close()
	found := false
	for _, r := range routes {
		found = found || (r.Path == "/hello" && r.Link == ts.URL+"/hello")
	}
	if !found {
		t.Errorf("routes lack /hello linked through the proxy: %+v", routes)
	}
	resp, err = http.Get(dash.URL + "/api/requests")
	if err != nil {
		t.Fatal(err)
	}
	var reqs []struct {
		Path   string
		Status int
	}
	if err := json.NewDecoder(resp.Body).Decode(&reqs); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	resp.Body.Close()
	if len(reqs) == 0 || reqs[0].Path != "/hello" || reqs[0].Status != 200 {
		t.Errorf("requests through fletch dev: %+v", reqs)
	}
	code, page := get(t, dash.URL+"/", "text/html")
	if code != 200 || !strings.Contains(page, "/static/app.js") {
		t.Errorf("dashboard page %d: %.200s", code, page)
	}
	if code, body := get(t, dash.URL+"/favicon.ico", ""); code != 200 || !strings.Contains(body, "<svg") {
		t.Errorf("favicon through the dashboard port: %d %q", code, body)
	}
}

// TestDevDashboardMutationsThroughTheProxy posts to a real app's dashboard
// through fletch dev's dashboard port, as the dashboard page does.
func TestDevDashboardMutationsThroughTheProxy(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": dashAppMain})
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.build = newDevBuilder(testLog{t}).build
	s.publicURL = ts.URL
	dash := httptest.NewServer(s.dashboardHandler())
	t.Cleanup(dash.Close)
	_, port, _ := net.SplitHostPort(dash.Listener.Addr().String())
	page := "http://localhost:" + port
	s.dashURL = page
	s.rebuild(t.Context())
	if _, ok := s.readAppSummary(t.Context(), 5*time.Second); !ok {
		t.Fatal("the app's dashboard did not come up")
	}
	send := func(method, host string, hdr http.Header) (int, string, http.Header) {
		t.Helper()
		req, _ := http.NewRequest(method, dash.URL+"/api/requests/clear", strings.NewReader("{}"))
		if method == http.MethodGet {
			req, _ = http.NewRequest(method, dash.URL+"/api/overview", nil)
		}
		req.Host = host
		for k, v := range hdr {
			req.Header[k] = v
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		return resp.StatusCode, b.String(), resp.Header
	}
	_, _, h := send(http.MethodGet, "localhost:"+port, nil)
	token := h.Get("X-Fletch-CSRF-Token")
	if token == "" {
		t.Fatal("no CSRF token through the dashboard port")
	}
	for _, tc := range []struct {
		name, host, origin, site string
		want                     int
	}{
		{"same origin on localhost", "localhost:" + port, page, "same-origin", 200},
		{"same origin on 127.0.0.1", "127.0.0.1:" + port, "http://127.0.0.1:" + port, "same-origin", 200},
		{"another loopback port", "localhost:" + port, "http://localhost:1", "", 403},
		{"foreign origin", "localhost:" + port, "https://evil.example", "", 403},
		{"cross-site fetch", "localhost:" + port, page, "cross-site", 403},
	} {
		hdr := http.Header{"X-Fletch-Csrf": {token}, "Origin": {tc.origin}}
		if tc.site != "" {
			hdr.Set("Sec-Fetch-Site", tc.site)
		}
		if code, body, _ := send(http.MethodPost, tc.host, hdr); code != tc.want {
			t.Errorf("%s: POST = %d, want %d: %s", tc.name, code, tc.want, body)
		}
	}
}
