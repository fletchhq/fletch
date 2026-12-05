package fletch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/quiver"
)

// clearDevEnv keeps the developer's own environment out of a test.
func clearDevEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"FLETCH_DEV", "FLETCH_DASHBOARD_ADDR", "FLETCH_NO_DASHBOARD", "FLETCH_DEV_PROXY", "FLETCH_DEV_DASHBOARD", "NO_COLOR", "CLICOLOR_FORCE"} {
		t.Setenv(k, "")
	}
}

type served struct {
	banner  []string
	appURL  string
	dashURL string
	lines   chan string
	stop    func()
}

// serveCLI runs the serve command with args and reads its banner, up to
// the assets row that ends it.
func serveCLI(t *testing.T, a *App, args ...string) *served {
	t.Helper()
	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- a.runCLI(ctx, append([]string{"serve", "--addr", "127.0.0.1:0"}, args...), strings.NewReader(""), pw, io.Discard)
		pw.Close()
	}()
	s := &served{lines: make(chan string, 256)}
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			s.lines <- sc.Text()
		}
		close(s.lines)
	}()
	for {
		select {
		case line, ok := <-s.lines:
			if !ok {
				t.Fatalf("serve ended before its banner finished: %v\n%s", <-done, strings.Join(s.banner, "\n"))
			}
			s.banner = append(s.banner, line)
			if _, rest, ok := strings.Cut(line, "App:"); ok {
				s.appURL = strings.TrimSpace(rest)
			}
			if _, rest, ok := strings.Cut(line, "Dashboard:"); ok {
				s.dashURL = strings.TrimSpace(rest)
			}
			if strings.HasPrefix(strings.TrimSpace(line), "assets") {
				s.stop = func() {
					cancel()
					select {
					case err := <-done:
						if err != nil {
							t.Errorf("serve returned %v", err)
						}
					case <-time.After(10 * time.Second):
						t.Error("serve did not stop when its context ended")
					}
				}
				t.Cleanup(s.stop)
				return s
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("no banner:\n%s", strings.Join(s.banner, "\n"))
		}
	}
}

func dashGet(t *testing.T, u string) (int, []byte, http.Header) {
	t.Helper()
	resp, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b, resp.Header
}

func port(t *testing.T, rawURL string) int {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatal(err)
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("no port in %q", rawURL)
	}
	return p
}

type welcomeEmail struct{ To string }

func (welcomeEmail) Kind() string { return "welcome_email" }

func dashApp(t *testing.T, opts ...Option) *App {
	t.Helper()
	a := cliApp(append([]Option{WithDevDashboard(DevDashboard{Panels: []DevPanel{{
		ID: "flags", Title: "Feature flags",
		Data: func(*http.Request) (any, error) { return []map[string]any{{"name": "beta", "on": true}}, nil },
	}}})}, opts...)...)
	quiver.Handle(a.Quiver(), func(context.Context, *quiver.Job[welcomeEmail]) error { return nil })
	if err := quiver.Every(a.Quiver(), "nightly-digest", quiver.Interval(24*time.Hour), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := a.Mailer().Send(context.Background(), mail.Message{From: "app@example.com", To: []string{"ada@example.com"}, Subject: "Welcome", Text: "Hi Ada", HTML: "<p>Hi <b>Ada</b></p>"}); err != nil {
		t.Fatal(err)
	}
	return a
}

func TestServeDevServesTheDashboardOnItsOwnPort(t *testing.T) {
	clearDevEnv(t)
	a := dashApp(t)
	s := serveCLI(t, a, "--dev")
	if !strings.HasPrefix(s.appURL, "http://localhost:") || !strings.HasPrefix(s.dashURL, "http://localhost:") {
		t.Fatalf("banner URLs app=%q dashboard=%q\n%s", s.appURL, s.dashURL, strings.Join(s.banner, "\n"))
	}
	if port(t, s.appURL) == port(t, s.dashURL) {
		t.Fatalf("the dashboard shares the app's port: %s", s.dashURL)
	}
	banner := strings.Join(s.banner, "\n")
	for _, want := range []string{" dev ", "ready in ", "routes", "database  none", "1 handler · 1 schedule", "dev inbox", "assets"} {
		if !strings.Contains(banner, want) {
			t.Errorf("banner lacks %q:\n%s", want, banner)
		}
	}
	if strings.Contains(banner, "\x1b[") {
		t.Errorf("banner to a pipe has ANSI escapes:\n%q", banner)
	}

	events, err := http.Get(s.dashURL + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer events.Body.Close()
	if events.StatusCode != http.StatusOK || events.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("/api/events = %d %s", events.StatusCode, events.Header.Get("Content-Type"))
	}
	sse := bufio.NewReader(events.Body)
	if line, _ := sse.ReadString('\n'); line != "event: hello\n" {
		t.Fatalf("first event line %q", line)
	}

	if code, body, _ := dashGet(t, s.appURL+"/hello"); code != 200 || string(body) != "hello" {
		t.Fatalf("GET /hello = %d %q", code, body)
	}
	logged := ""
	for logged == "" {
		select {
		case logged = <-s.lines:
		case <-time.After(5 * time.Second):
			t.Fatal("no request log line for GET /hello")
		}
	}
	if !strings.Contains(logged, "GET") || !strings.Contains(logged, "/hello 200") {
		t.Errorf("request log line %q", logged)
	}
	var ev devRequest
	for {
		line, err := sse.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"path":"/hello"`) {
			if err := json.Unmarshal([]byte(data), &ev); err != nil {
				t.Fatal(err)
			}
			break
		}
	}
	if ev.Method != "GET" || ev.Status != 200 || ev.Bytes != 5 {
		t.Errorf("request event %+v", ev)
	}

	for _, p := range []string{"/", "/static/app.js", "/static/app.css"} {
		code, body, h := dashGet(t, s.dashURL+p)
		if code != 200 || len(body) == 0 || h.Get("Content-Security-Policy") == "" {
			t.Errorf("GET %s = %d, %d bytes, CSP %q", p, code, len(body), h.Get("Content-Security-Policy"))
		}
	}
	if _, body, _ := dashGet(t, s.dashURL+"/"); bytes.Contains(body, []byte("://cdn")) || bytes.Contains(body, []byte("https://")) {
		t.Error("the dashboard page loads something from outside the app")
	}

	api := func(name string, v any) {
		t.Helper()
		code, body, h := dashGet(t, s.dashURL+"/api/"+name)
		if code != 200 || h.Get("Content-Type") != "application/json" {
			t.Fatalf("/api/%s = %d %s: %s", name, code, h.Get("Content-Type"), body)
		}
		if err := json.Unmarshal(body, v); err != nil {
			t.Fatalf("/api/%s: %v\n%s", name, err, body)
		}
	}
	var panels []map[string]string
	api("panels", &panels)
	var ids []string
	for _, p := range panels {
		ids = append(ids, p["id"])
	}
	if got := strings.Join(ids, ","); got != "overview,routes,requests,jobs,mail,commands,flags" {
		t.Errorf("panels = %s", got)
	}

	var ov struct {
		App, Version, Mode           string
		AppURL                       string `json:"app_url"`
		Routes, Commands, Goroutines int
		GoVersion                    string                     `json:"go_version"`
		Subsystems                   map[string]json.RawMessage `json:"subsystems"`
	}
	api("overview", &ov)
	if ov.Routes == 0 || ov.Commands < 4 || ov.Goroutines == 0 || ov.GoVersion == "" || ov.Subsystems["quiver"] == nil {
		t.Errorf("overview %+v", ov)
	}

	var routes []dashRoute
	api("routes", &routes)
	found := false
	for _, r := range routes {
		if r.Path == "/hello" {
			found = r.Link == s.appURL+"/hello" && r.Name == "hello"
		}
	}
	if !found {
		t.Errorf("routes lack /hello with a link: %+v", routes)
	}

	var reqs []devRequest
	api("requests", &reqs)
	if len(reqs) == 0 || reqs[0].Path != "/hello" || reqs[0].Status != 200 {
		t.Errorf("requests %+v", reqs)
	}

	var jobs struct {
		Provider  string
		Listed    bool
		Handlers  []string
		Schedules []quiver.ScheduleInfo
	}
	api("jobs", &jobs)
	if !jobs.Listed || strings.Join(jobs.Handlers, ",") != "welcome_email" || len(jobs.Schedules) != 1 || jobs.Schedules[0].Name != "nightly-digest" {
		t.Errorf("jobs %+v", jobs)
	}

	var ml struct {
		Inbox    bool
		Messages []dashMail
	}
	api("mail", &ml)
	if !ml.Inbox || len(ml.Messages) != 1 || ml.Messages[0].Subject != "Welcome" || ml.Messages[0].HTML == "" {
		t.Errorf("mail %+v", ml)
	}

	var cmds []cli.CommandSpec
	api("commands", &cmds)
	if len(cmds) < 4 || cmds[0].Name != "serve" {
		t.Errorf("commands %+v", cmds)
	}

	var flags []map[string]any
	api("flags", &flags)
	if len(flags) != 1 || flags[0]["name"] != "beta" {
		t.Errorf("custom panel %+v", flags)
	}
	if code, _, _ := dashGet(t, s.dashURL+"/api/nope"); code != http.StatusNotFound {
		t.Errorf("unknown panel = %d", code)
	}
}

func TestDashboardRefusesOtherHosts(t *testing.T) {
	clearDevEnv(t)
	s := serveCLI(t, dashApp(t), "--dev")
	req, _ := http.NewRequest(http.MethodGet, s.dashURL+"/api/overview", nil)
	req.Host = "attacker.example:" + strconv.Itoa(port(t, s.dashURL))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("a rebinding Host got %d", resp.StatusCode)
	}
	resp, err = http.Post(s.dashURL+"/api/overview", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST got %d", resp.StatusCode)
	}
}

// TestDashboardServesAFavicon: a fresh browser profile asks for
// /favicon.ico; a 404 there is a console error on every dashboard load.
func TestDashboardServesAFavicon(t *testing.T) {
	d := cliApp().newDashboard(&requestRing{}, "http://localhost:3000")
	rec := httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/favicon.ico", nil))
	if rec.Code/100 != 2 || !strings.Contains(rec.Body.String(), "<svg") || rec.Header().Get("Content-Type") != "image/svg+xml" {
		t.Fatalf("GET /favicon.ico = %d %q %q", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	rec = httptest.NewRecorder()
	d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost/", nil))
	if !strings.Contains(rec.Body.String(), `<link rel="icon" href="data:image/svg+xml,`) {
		t.Fatalf("index.html links no data: icon:\n%s", rec.Body.String())
	}
}

// TestDashboardCarriesTheBrand pins the Nock tile favicon, the Vane F
// symbol and the amber palette, and keeps the old magenta out.
func TestDashboardCarriesTheBrand(t *testing.T) {
	d := cliApp().newDashboard(&requestRing{}, "http://localhost:3000")
	get := func(path string) (*httptest.ResponseRecorder, string) {
		rec := httptest.NewRecorder()
		d.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil))
		return rec, rec.Body.String()
	}
	rec, icon := get("/favicon.ico")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/svg+xml" ||
		!strings.Contains(icon, `fill-rule="evenodd"`) || !strings.Contains(icon, "#18181B") || strings.Contains(icon, "#E6972A") {
		t.Fatalf("GET /favicon.ico = %d %q %q", rec.Code, rec.Header().Get("Content-Type"), icon)
	}
	_, page := get("/")
	for _, want := range []string{"M2.6 28.355", `id="i-fletch" viewBox="0 0 32 32"`, "fill-rule='evenodd'", "%2318181B", `class="brandtile"`} {
		if !strings.Contains(page, want) {
			t.Errorf("index.html lacks %q", want)
		}
	}
	for _, old := range []string{"a21caf", "E6972A"} {
		if strings.Contains(page, old) {
			t.Errorf("index.html still carries the old %s mark", old)
		}
	}
	_, css := get("/static/app.css")
	for _, want := range []string{"light-dark(#FAFAFA, #09090B)", "light-dark(#18181B, #FAFAFA)", "--row: 36px", "JetBrains Mono", "Inter"} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css lacks %q", want)
		}
	}
	for _, old := range []string{"#a21caf", "#e6972a", "#f5b544", "#8a5300"} {
		if strings.Contains(strings.ToLower(css), old) {
			t.Errorf("app.css still carries %s", old)
		}
	}
}

func TestDashboardTakesTheNextPortWhenBusy(t *testing.T) {
	clearDevEnv(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	busyPort := busy.Addr().(*net.TCPAddr).Port
	s := serveCLI(t, dashApp(t), "--dev", "--dashboard-addr", busy.Addr().String())
	if s.dashURL == "" || port(t, s.dashURL) == busyPort {
		t.Fatalf("dashboard %q on the busy port %d", s.dashURL, busyPort)
	}
	if code, _, _ := dashGet(t, s.dashURL+"/api/overview"); code != 200 {
		t.Errorf("dashboard on the next port = %d", code)
	}
}

func TestDashboardOnlyInDevMode(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		args    []string
		dash    bool
		mode    string
		options []Option
	}{
		{name: "prod", mode: " prod "},
		{name: "--dev", args: []string{"--dev"}, dash: true, mode: " dev "},
		{name: "FLETCH_DEV=1", env: map[string]string{"FLETCH_DEV": "1"}, dash: true, mode: " dev "},
		{name: "--no-dashboard", args: []string{"--dev", "--no-dashboard"}, mode: " dev "},
		{name: "FLETCH_NO_DASHBOARD=1", env: map[string]string{"FLETCH_DEV": "1", "FLETCH_NO_DASHBOARD": "1"}, mode: " dev "},
		{name: "WithDevDashboard Disabled", args: []string{"--dev"}, mode: " dev ", options: []Option{WithDevDashboard(DevDashboard{Disabled: true})}},
		{name: "WithDevDashboard in prod", mode: " prod ", options: []Option{WithDevDashboard(DevDashboard{Addr: "127.0.0.1:0"})}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearDevEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			s := serveCLI(t, cliApp(tc.options...), tc.args...)
			banner := strings.Join(s.banner, "\n")
			if (s.dashURL != "") != tc.dash {
				t.Errorf("dashboard URL %q, want dashboard=%v\n%s", s.dashURL, tc.dash, banner)
			}
			if !strings.Contains(banner, tc.mode) {
				t.Errorf("banner lacks mode %q:\n%s", tc.mode, banner)
			}
			if code, _, _ := dashGet(t, s.appURL+"/hello"); code != 200 {
				t.Errorf("app = %d", code)
			}
		})
	}
}

func TestDashboardAddr(t *testing.T) {
	app := &net.TCPAddr{IP: net.IPv4zero, Port: 8080}
	for _, tc := range []struct {
		explicit string
		app      net.Addr
		want     string
		err      bool
	}{
		{"", app, "127.0.0.1:9080", false},
		{"", &net.TCPAddr{Port: 65000}, "127.0.0.1:0", false},
		{":3001", app, "127.0.0.1:3001", false},
		{"localhost:3001", app, "localhost:3001", false},
		{"[::1]:3001", app, "[::1]:3001", false},
		{"0.0.0.0:3001", app, "", true},
		{"192.168.1.20:3001", app, "", true},
		{"3001", app, "", true},
	} {
		got, err := dashboardAddr(tc.explicit, tc.app)
		if (err != nil) != tc.err || got != tc.want {
			t.Errorf("dashboardAddr(%q, %v) = %q, %v; want %q, err=%v", tc.explicit, tc.app, got, err, tc.want, tc.err)
		}
	}
}

func TestServeRefusesANonLoopbackDashboard(t *testing.T) {
	clearDevEnv(t)
	var out bytes.Buffer
	err := cliApp().runCLI(context.Background(), []string{"serve", "--addr", "127.0.0.1:0", "--dev", "--dashboard-addr", "0.0.0.0:0"}, strings.NewReader(""), &out, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "loopback only") {
		t.Fatalf("err = %v", err)
	}
}

func TestRequestRingKeepsTheLatest(t *testing.T) {
	var r requestRing
	for i := range requestRingSize + 50 {
		r.add(devRequest{Path: "/" + strconv.Itoa(i)})
	}
	got := r.list()
	if len(got) != requestRingSize || got[0].Path != "/249" || got[len(got)-1].Path != "/50" || got[0].ID != 250 {
		t.Errorf("ring has %d, newest %+v, oldest %+v", len(got), got[0], got[len(got)-1])
	}
}

func TestBannerURLs(t *testing.T) {
	clearDevEnv(t)
	a := cliApp()
	ifaces := func() ([]net.Addr, error) {
		return []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1")}, &net.IPNet{IP: net.ParseIP("192.168.1.20")}}, nil
	}
	var out bytes.Buffer
	a.writeBanner(&out, banner{dev: true, addr: "0.0.0.0:8080", dashURL: "http://localhost:9080", ready: 42 * time.Millisecond}, ifaces)
	text := out.String()
	for _, want := range []string{"App:        http://localhost:8080", "Network:    http://192.168.1.20:8080", "Dashboard:  http://localhost:9080", "ready in 42 ms", " dev "} {
		if !strings.Contains(text, want) {
			t.Errorf("banner lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "0.0.0.0") || strings.Contains(text, "\x1b[") {
		t.Errorf("banner shows a bind address or ANSI escapes:\n%q", text)
	}

	out.Reset()
	a.writeBanner(&out, banner{addr: "127.0.0.1:8080"}, ifaces)
	if text := out.String(); strings.Contains(text, "Network:") || strings.Contains(text, "Dashboard:") || !strings.Contains(text, " prod ") {
		t.Errorf("loopback prod banner:\n%s", text)
	}
}

func TestBannerColor(t *testing.T) {
	clearDevEnv(t)
	a := cliApp()
	var out bytes.Buffer
	t.Setenv("CLICOLOR_FORCE", "1")
	a.writeBanner(&out, banner{addr: ":8080"}, nil)
	if !strings.Contains(out.String(), "\x1b[") {
		t.Error("CLICOLOR_FORCE=1 banner has no styling")
	}
	if got := cli.StripANSI(out.String()); !strings.Contains(got, "App:        http://localhost:8080") {
		t.Errorf("styled banner misaligned:\n%s", got)
	}
	t.Setenv("NO_COLOR", "1")
	out.Reset()
	a.writeBanner(&out, banner{addr: ":8080"}, nil)
	if strings.Contains(out.String(), "\x1b[") {
		t.Errorf("NO_COLOR banner has ANSI escapes: %q", out.String())
	}
}

func TestJSONOutputIsPureWithForcedColor(t *testing.T) {
	clearDevEnv(t)
	t.Setenv("CLICOLOR_FORCE", "1")
	a := cliApp()
	for _, args := range [][]string{{"routes", "--json"}, {"--fletch-commands", "--json"}, {"--fletch-inspect"}} {
		out, _, err := runApp(t, a, args...)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if strings.Contains(out, "\x1b[") || !json.Valid([]byte(out)) {
			t.Errorf("%v is not pure JSON:\n%q", args, out)
		}
	}
	out, _, _ := runApp(t, a, "routes")
	if !strings.Contains(out, "\x1b[") {
		t.Error("routes with CLICOLOR_FORCE=1 has no styling")
	}
}

func TestDevRequestLogColorsStatus(t *testing.T) {
	clearDevEnv(t)
	t.Setenv("CLICOLOR_FORCE", "1")
	var ring requestRing
	var log bytes.Buffer
	h := devRequestLog(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		w.WriteHeader(code)
	}), &ring, &log)
	srv := &http.Server{Handler: h}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	for _, c := range []int{204, 302, 404, 503} {
		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/"+strconv.Itoa(c), nil)
		resp, err := (&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil && !errors.Is(err, http.ErrUseLastResponse) {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	for i, want := range []string{"\x1b[32m204", "\x1b[36m302", "\x1b[33m404", "\x1b[31m503"} {
		if i >= len(lines) || !strings.Contains(lines[i], want) {
			t.Errorf("log line %d lacks %q: %q", i, want, lines)
		}
	}
	if got := ring.list(); len(got) != 4 || got[0].Error != "Service Unavailable" {
		t.Errorf("ring %+v", got)
	}
}
