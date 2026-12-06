package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/assets/pipeline"
	"github.com/fletchhq/fletch/ax"
)

var stubApp string

func TestMain(m *testing.M) {
	if os.Getenv("FLETCH_DEV_SIGTERM_HELPER") == "1" {
		os.Exit(devCmd(context.Background(), []string{"--addr", "127.0.0.1:0", "--no-dashboard"}, os.Stdout, os.Stderr))
	}
	if os.Getenv("FLETCH_MCP_HELPER") == "1" {
		os.Exit(serveTestMCP())
	}
	dir, err := os.MkdirTemp("", "fletch-stubapp-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	stubApp = filepath.Join(dir, exeName("stubapp"))
	cmd := exec.Command("go", "build", "-o", stubApp, "./testdata/stubapp")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "building the stub app: %v\n%s", err, out)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// fakeBuild "builds" the stub app: each good build is a new STUB_VERSION.
type fakeBuild struct {
	mu   sync.Mutex
	n    int
	fail []ax.Diagnostic
	env  []string
}

func (f *fakeBuild) set(fail []ax.Diagnostic, env ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail, f.env = fail, env
}

func (f *fakeBuild) build(context.Context) (launch, []ax.Diagnostic, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return launch{}, f.fail, nil
	}
	f.n++
	return launch{path: stubApp, env: append([]string{"STUB_VERSION=" + strconv.Itoa(f.n)}, f.env...)}, nil, nil
}

// fakeAssets is a dev pipeline whose Changed returns fixed events.
type fakeAssets struct {
	mu      sync.Mutex
	events  []pipeline.DevEvent
	err     error
	changed [][]string
}

func (a *fakeAssets) Changed(_ context.Context, paths []string) ([]pipeline.DevEvent, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.changed = append(a.changed, paths)
	return a.events, a.err
}

func (a *fakeAssets) Build(context.Context, string) (*assets.Manifest, error) { return nil, nil }

func (a *fakeAssets) Emit(context.Context, string, string, []byte) (assets.Asset, error) {
	return assets.Asset{}, nil
}

func (a *fakeAssets) DevHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		_, _ = io.WriteString(w, "body{color:red}")
	})
}

type testLog struct{ t *testing.T }

func (l testLog) Write(b []byte) (int, error) {
	l.t.Log(strings.TrimRight(string(b), "\n"))
	return len(b), nil
}

func newTestDev(t *testing.T, fb *fakeBuild, fa *fakeAssets) (*devServer, *httptest.Server) {
	t.Helper()
	s := newDevServer(testLog{t}, fb.build, fa)
	s.stopTimeout = 2 * time.Second
	s.startTimeout = 10 * time.Second
	ts := httptest.NewServer(s)
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
		s.shutdown()
	})
	return s, ts
}

func get(t *testing.T, url, accept string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// sse subscribes to /_fletch/dev and returns its events.
func sse(t *testing.T, base string) <-chan devEvent {
	t.Helper()
	resp, err := http.Get(base + "/_fletch/dev")
	if err != nil {
		t.Fatal(err)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	ch := make(chan devEvent, 32)
	go func() {
		defer resp.Body.Close()
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			if !ok {
				continue
			}
			var e devEvent
			if json.Unmarshal([]byte(data), &e) == nil {
				ch <- e
			}
		}
	}()
	t.Cleanup(func() { resp.Body.Close() })
	return ch
}

func expectEvent(t *testing.T, ch <-chan devEvent, typ string) devEvent {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e := <-ch:
			if e.Type == typ {
				return e
			}
		case <-timeout:
			t.Fatalf("no %q event", typ)
		}
	}
}

func current(s *devServer) *appProc {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

func TestDevHoldsRequestsUntilTheFirstBuild(t *testing.T) {
	fb := &fakeBuild{}
	s, ts := newTestDev(t, fb, nil)
	got := make(chan string, 1)
	go func() {
		code, body := get(t, ts.URL+"/", "text/html")
		got <- strconv.Itoa(code) + " " + body
	}()
	time.Sleep(100 * time.Millisecond)
	s.rebuild(t.Context())
	select {
	case res := <-got:
		if !strings.HasPrefix(res, "200 <html><body><p>v=1</p>"+devScriptTag+"</body></html>") {
			t.Fatalf("held request got %q", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("held request never finished")
	}
}

func TestDevSwapsUpstreamWithoutDroppingRequests(t *testing.T) {
	fb := &fakeBuild{}
	s, ts := newTestDev(t, fb, nil)
	events := sse(t, ts.URL)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	first := current(s)

	var failures atomic.Int32
	var served atomic.Int32
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				resp, err := http.Get(ts.URL + "/slow")
				if err != nil {
					failures.Add(1)
					continue
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					failures.Add(1)
				}
				served.Add(1)
			}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	time.Sleep(300 * time.Millisecond)
	close(stop)
	wg.Wait()

	if n := failures.Load(); n != 0 {
		t.Fatalf("%d of %d requests failed across the swap", n, served.Load())
	}
	if _, body := get(t, ts.URL+"/", ""); !strings.Contains(body, "v=2") {
		t.Fatalf("after swap: %q", body)
	}
	select {
	case <-first.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the old process was not stopped")
	}
	if runtime.GOOS != "windows" && !slices.Contains(s.logs.tail(100, ""), "stub 1 stopped") {
		t.Errorf("old process did not shut down gracefully: %q", s.logs.tail(20, ""))
	}
}

func TestDevLiveMountErrorShowsOverlay(t *testing.T) {
	fb := &fakeBuild{}
	s, ts := newTestDev(t, fb, &fakeAssets{})
	s.rebuild(t.Context())

	code, page := get(t, ts.URL+"/live-fail", "text/html")
	if code != http.StatusInternalServerError || !strings.Contains(page, "W5001") ||
		!strings.Contains(page, "Live Mount failed: PathValue(id) is empty") || !strings.Contains(page, devScriptTag) {
		t.Fatalf("HTML overlay %d:\n%s", code, page)
	}
	code, body := get(t, ts.URL+"/live-fail", "application/json")
	var res struct {
		Error       string          `json:"error"`
		Diagnostics []ax.Diagnostic `json:"diagnostics"`
	}
	if code != http.StatusInternalServerError || json.Unmarshal([]byte(body), &res) != nil || res.Error != "live_mount_failed" ||
		len(res.Diagnostics) != 1 || res.Diagnostics[0].Code != "W5001" {
		t.Fatalf("JSON overlay %d: %s", code, body)
	}
}

func TestDevErrorOverlayAndRecovery(t *testing.T) {
	fb := &fakeBuild{}
	fa := &fakeAssets{}
	s, ts := newTestDev(t, fb, fa)
	events := sse(t, ts.URL)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	running := current(s)

	broken := ax.Diagnostic{Code: "GO", Severity: ax.SeverityError, File: "app/pages/board.crest", Line: 3, Col: 5,
		Message: "b.Nmae undefined (type *TaskBoard has no field or method Nmae)", Fix: &ax.Fix{Kind: ax.FixNone}}
	fb.set([]ax.Diagnostic{broken})
	s.changed(t.Context(), []string{"app/pages/board.crest"})
	expectEvent(t, events, "error")

	code, page := get(t, ts.URL+"/boards/1", "text/html,application/xhtml+xml")
	if code != http.StatusInternalServerError || !strings.Contains(page, "app/pages/board.crest:3:5") ||
		!strings.Contains(page, "b.Nmae undefined") || !strings.Contains(page, devScriptTag) {
		t.Fatalf("HTML overlay %d:\n%s", code, page)
	}
	code, body := get(t, ts.URL+"/api/tasks", "application/json")
	var res struct {
		Error       string          `json:"error"`
		Diagnostics []ax.Diagnostic `json:"diagnostics"`
	}
	if code != http.StatusInternalServerError || json.Unmarshal([]byte(body), &res) != nil || res.Error != "build_failed" ||
		len(res.Diagnostics) != 1 || res.Diagnostics[0].File != broken.File || res.Diagnostics[0].Line != 3 {
		t.Fatalf("JSON overlay %d: %s", code, body)
	}
	if current(s) != running || running.exited() {
		t.Fatal("a failed build replaced or stopped the running app")
	}
	if code, css := get(t, ts.URL+"/assets/app.css", ""); code != 200 || css != "body{color:red}" {
		t.Fatalf("assets during a broken build: %d %q", code, css)
	}

	fb.set(nil)
	s.changed(t.Context(), []string{"app/pages/board.crest"})
	expectEvent(t, events, "reload")
	if code, body := get(t, ts.URL+"/", "text/html"); code != 200 || !strings.Contains(body, "v=2") {
		t.Fatalf("after recovery: %d %q", code, body)
	}
	if len(fa.changed) != 2 {
		t.Errorf("template changes should also rebuild CSS: %v", fa.changed)
	}

	fb.set(nil, "STUB_FAIL=1")
	s.rebuild(t.Context())
	expectEvent(t, events, "error")
	if code, body := get(t, ts.URL+"/", "application/json"); code != 500 || !strings.Contains(body, "exited before it accepted connections") || !strings.Contains(body, "stub 3 crashing") {
		t.Fatalf("crashing build: %d %s", code, body)
	}
}

func TestDevCSSSwapKeepsTheApp(t *testing.T) {
	fb := &fakeBuild{}
	fa := &fakeAssets{events: []pipeline.DevEvent{{Kind: pipeline.DevCSS, Paths: []string{"app.css"}}}}
	s, ts := newTestDev(t, fb, fa)
	events := sse(t, ts.URL)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	running := current(s)

	s.changed(t.Context(), []string{"assets/app.css"})
	if e := expectEvent(t, events, "css"); !slices.Equal(e.Paths, []string{"app.css"}) {
		t.Fatalf("css event %+v", e)
	}
	if current(s) != running || fb.n != 1 {
		t.Fatal("a CSS change restarted the app")
	}

	fa.mu.Lock()
	fa.err = errors.New("tailwind: unexpected token")
	fa.mu.Unlock()
	s.changed(t.Context(), []string{"assets/app.css"})
	expectEvent(t, events, "error")
	if code, body := get(t, ts.URL+"/", "application/json"); code != 500 || !strings.Contains(body, `"code":"W0402"`) || !strings.Contains(body, "unexpected token") {
		t.Fatalf("asset failure: %d %s", code, body)
	}
	fa.mu.Lock()
	fa.err = nil
	fa.mu.Unlock()
	s.changed(t.Context(), []string{"assets/app.css"})
	expectEvent(t, events, "reload")
	if code, _ := get(t, ts.URL+"/", ""); code != 200 {
		t.Fatalf("after the asset fix: %d", code)
	}

	s.changed(t.Context(), []string{"main.go"})
	expectEvent(t, events, "reload")
	if _, body := get(t, ts.URL+"/", ""); !strings.Contains(body, "v=2") {
		t.Fatalf(".go change did not rebuild: %q", body)
	}
}

func TestDevRuntimeAXSocket(t *testing.T) {
	dir := t.TempDir()
	if _, err := callDev(t.Context(), dir, "logs", []byte(`{}`)); !errors.Is(err, error(errNoDev)) {
		t.Fatalf("no dev server: %v", err)
	}
	fb := &fakeBuild{}
	s, ts := newTestDev(t, fb, nil)
	closeAX, err := s.listenAX(dir, ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	s.rebuild(t.Context())

	call := func(tool, args string) (string, error) {
		out, err := callDev(t.Context(), dir, tool, json.RawMessage(args))
		return string(out), err
	}
	if out, err := call("logs", `{"n":50,"contains":"stub 1"}`); err != nil || !strings.Contains(out, `"stub 1 starting"`) {
		t.Fatalf("logs: %s %v", out, err)
	}
	if out, err := call("last_error", `{}`); err != nil || out != "null" {
		t.Fatalf("last_error with no error: %s %v", out, err)
	}
	if out, err := call("query", `{"sql":"select 1"}`); err != nil || !strings.Contains(out, `"read_only":true`) {
		t.Fatalf("query forwarded to the app: %s %v", out, err)
	}
	var te *ax.ToolError
	if _, err := call("live_state", `{"session":"x"}`); !errors.As(err, &te) || te.Code != "unsupported" {
		t.Fatalf("live_state on an app without it: %v", err)
	}
	if _, err := call("routes", `{}`); !errors.As(err, &te) || te.Code != "unknown_tool" {
		t.Fatalf("static tool on the socket: %v", err)
	}

	fb.set([]ax.Diagnostic{{Code: "W0300", Severity: ax.SeverityError, File: "a.crest", Line: 1, Col: 2, Message: "unclosed {if}"}})
	s.rebuild(t.Context())
	out, err := call("last_error", `{}`)
	var d ax.Diagnostic
	if err != nil || json.Unmarshal([]byte(out), &d) != nil || d.Code != "W0300" || d.File != "a.crest" {
		t.Fatalf("last_error: %s %v", out, err)
	}

	t.Chdir(dir)
	var stdout, stderr strings.Builder
	if code := inspectTool(t.Context(), []string{"last_error", "--json"}, &stdout, &stderr); code != 0 || !strings.Contains(stdout.String(), `"code": "W0300"`) {
		t.Fatalf("fletch inspect last_error: %d %s %s", code, stdout.String(), stderr.String())
	}

	closeAX()
	if _, err := call("logs", `{}`); !errors.Is(err, error(errNoDev)) {
		t.Fatalf("after shutdown: %v", err)
	}
}

func TestAddScript(t *testing.T) {
	for in, want := range map[string]string{
		"<html><BODY>x</BODY></html>": "<html><BODY>x" + devScriptTag + "</BODY></html>",
		"<p>fragment</p>":             "<p>fragment</p>" + devScriptTag,
	} {
		if got := string(addScript([]byte(in))); got != want {
			t.Errorf("addScript(%q) = %q", in, got)
		}
	}
}

func TestWatcher(t *testing.T) {
	dir := t.TempDir()
	write := func(name, src string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("main.go", "package main")
	write("views/page.crest", "<p></p>")
	write("assets/app.css", "a{}")
	write("README.md", "x")
	w := newWatcher(dir)
	if got := w.scan(); len(got) != 0 {
		t.Fatalf("first scan after setup: %v", got)
	}

	write("main.go", "package main // edit")
	write("views/page_crest.go", "generated")
	write("views/page_bind.go", "generated")
	write("views/page_test.go", "test")
	write("assets/gen/icon.abc.svg", "artifact")
	write(".fletch/bin/app", "binary")
	write("data/app.db", "db")
	write("README.md", "y")
	write("assets/img/new.png", "png")
	os.Remove(filepath.Join(dir, "views", "page.crest"))
	if got := w.scan(); !slices.Equal(got, []string{"assets/img/new.png", "main.go", "views/page.crest"}) {
		t.Fatalf("scan = %v", got)
	}

	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(dir, "assets", "app.css"), later, later); err != nil {
		t.Fatalf("os.Chtimes: %v", err)
	}
	if got := w.scan(); len(got) != 0 {
		t.Fatalf("a touch without a content change was reported: %v", got)
	}
	write("go.sum", "x")
	if got := w.scan(); !slices.Equal(got, []string{"go.sum"}) {
		t.Fatalf("scan = %v", got)
	}
}

// TestDevBuilderRealApp runs the real build on a generated app: it serves
// through the proxy, and template and Go errors come back as diagnostics
// at their source positions.
func TestDevBuilderRealApp(t *testing.T) {
	viewsMain := strings.Replace(appMain, `"github.com/fletchhq/fletch/router"`, "\"github.com/fletchhq/fletch/router\"\n\n\t\"example.com/app/views\"", 1)
	viewsMain = strings.Replace(viewsMain, "func main() {", "var _ = (*views.Page).Render\n\nfunc main() {", 1)
	dir := fletchApp(t, map[string]string{
		"main.go":          viewsMain,
		"views/page.go":    "package views\n\ntype Page struct{ Title string }\n\nfunc (p *Page) Noop() {}\n",
		"views/page.crest": "<main>\n  <h1>{p.Title}</h1>\n</main>\n",
	})
	b := newDevBuilder(testLog{t})
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.build = b.build
	s.rebuild(t.Context())
	if code, body := get(t, ts.URL+"/hello", ""); code != 200 || body != "hello" {
		t.Fatalf("GET /hello through fletch dev: %d %q", code, body)
	}
	if _, err := os.Stat(filepath.Join(dir, "views", "page_crest.go")); err != nil {
		t.Fatalf("templates were not generated: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "views", "page.crest"), []byte("<main>\n  <h1>{p.Title}</h1>\n  <p>{p.Missing}</p>\n</main>\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	_, diags, err := b.build(t.Context())
	if err != nil || len(diags) != 1 || diags[0].Code != "GO" || diags[0].File != "views/page.crest" || diags[0].Line != 3 || !strings.Contains(diags[0].Message, "Missing") {
		t.Fatalf("Go error in a template: %+v %v", diags, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "views", "page.crest"), []byte("<main>\n  {if p.Title != \"\"}\n</main>\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	_, diags, err = b.build(t.Context())
	if err != nil || len(diags) == 0 || diags[0].Code != "W0300" || diags[0].File != filepath.Join("views", "page.crest") {
		t.Fatalf("template syntax error: %+v %v", diags, err)
	}

	if err := os.WriteFile(filepath.Join(dir, "views", "page.crest"), []byte("<main>{p.Title}</main>\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte(strings.Replace(viewsMain, `w.Write([]byte("hello"))`, `w.Write(hello)`, 1)), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	_, diags, err = b.build(t.Context())
	if err != nil || len(diags) != 1 || diags[0].Code != "GO" || diags[0].File != "main.go" || diags[0].Line != 18 || diags[0].Message != "undefined: hello" {
		t.Fatalf("Go error: %+v %v", diags, err)
	}
}

// TestDevRuntimeToolsNeedJSON: a runtime tool answered with an HTML 200,
// as a catch-all route would, is an error, and the proxy does not expose
// the app's AX tools to pages.
func TestDevRuntimeToolsNeedJSON(t *testing.T) {
	dir := t.TempDir()
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	closeAX, err := s.listenAX(dir, ts.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer closeAX()
	s.rebuild(t.Context())
	out, err := callDev(t.Context(), dir, "jobs", json.RawMessage(`{}`))
	var te *ax.ToolError
	if !errors.As(err, &te) || te.Code != "app_bad_response" || strings.Contains(string(out), "catch-all") {
		t.Fatalf("HTML answer to jobs: %s %v", out, err)
	}
	if out, err := callDev(t.Context(), dir, "query", json.RawMessage(`{"sql":"select 1"}`)); err != nil || !strings.Contains(string(out), `"read_only":true`) {
		t.Fatalf("JSON answer to query: %s %v", out, err)
	}
	for _, p := range []string{"/_fletch/ax/query", "/_fletch//ax/query", "/x/../_fletch/ax/query"} {
		resp, err := http.Post(ts.URL+p, "application/json", strings.NewReader(`{"sql":"select 1"}`))
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound || strings.Contains(string(b), "read_only") {
			t.Fatalf("POST %s through the proxy: %d %s", p, resp.StatusCode, b)
		}
	}
}

func TestSelectAssetPipeline(t *testing.T) {
	vite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "vite "+r.URL.Path)
	}))
	defer vite.Close()
	root := t.TempDir()
	p := selectAssetPipeline(ax.SubsystemInfo{Provider: "vite", Settings: map[string]string{"root": root, "mode": "dev", "dev_server": vite.URL}}, true)
	vp, ok := p.(*pipeline.VitePipeline)
	if !ok {
		t.Fatalf("vite provider: pipeline %T, want *pipeline.VitePipeline", p)
	}
	rec := httptest.NewRecorder()
	vp.DevHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/src/main.ts", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "vite /assets/src/main.ts" {
		t.Fatalf("DevHandler did not proxy to the reported dev server: %d %q", rec.Code, rec.Body.String())
	}
	a, err := vp.Emit(t.Context(), "icon", ".svg", []byte("<svg/>"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(a.Logical))); err != nil {
		t.Fatalf("Emit did not write under the reported root: %+v %v", a, err)
	}

	if p := selectAssetPipeline(ax.SubsystemInfo{Provider: "assets.default"}, true); func() bool { _, ok := p.(*pipeline.Default); return !ok }() {
		t.Fatalf("default provider: pipeline %T, want *pipeline.Default", p)
	}
	if p := selectAssetPipeline(ax.SubsystemInfo{}, true); func() bool { _, ok := p.(*pipeline.Default); return !ok }() {
		t.Fatalf("uninspectable app: pipeline %T, want *pipeline.Default", p)
	}
	if p := selectAssetPipeline(ax.SubsystemInfo{Provider: "assets.default"}, false); p != nil {
		t.Fatalf("no assets dir: pipeline %T, want nil", p)
	}
}

// TestDevReadsViteFromTheApp: fletch dev asks the built app for its assets
// subsystem and gets the Vite root and dev server it was configured with.
func TestDevReadsViteFromTheApp(t *testing.T) {
	main := strings.Replace(appMain, `"github.com/fletchhq/fletch/router"`, "\"github.com/fletchhq/fletch/assets\"\n\t\"github.com/fletchhq/fletch/router\"", 1)
	main = strings.Replace(main, "fletch.New(", `fletch.New(fletch.WithAssets(assets.Vite(assets.ViteRoot("web"), assets.ViteDevServer("http://localhost:5199"))), `, 1)
	fletchApp(t, map[string]string{"main.go": main})
	info := appAssets(t.Context(), testLog{t})
	if info.Provider != "vite" || info.Settings["root"] != "web" || info.Settings["dev_server"] != "http://localhost:5199" {
		t.Fatalf("assets subsystem = %+v", info)
	}
	if _, ok := selectAssetPipeline(info, false).(*pipeline.VitePipeline); !ok {
		t.Fatal("the app's Vite resolver did not select the Vite pipeline")
	}
}

// TestDevStartsTheViteDevServer: for a Vite app, fletch dev runs the Vite
// dev server itself and proxies /assets/ to it. The stub app stands in for
// Vite: it listens on FLETCH_ADDR.
func TestDevStartsTheViteDevServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	t.Setenv("FLETCH_ADDR", addr)
	t.Setenv("STUB_VERSION", "vite")

	info := ax.SubsystemInfo{Provider: "vite", Settings: map[string]string{"root": t.TempDir(), "mode": "dev", "dev_server": "http://" + addr}}
	p := selectAssetPipeline(info, false, pipeline.ViteDevCommand(stubApp), pipeline.ViteDevLog(testLog{t}))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stop, err := startAssets(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	s := newDevServer(testLog{t}, (&fakeBuild{}).build, p)
	ts := httptest.NewServer(s)
	defer ts.Close()
	if code, body := get(t, ts.URL+"/assets/src/main.ts", ""); code != http.StatusOK || body != "stub vite asset /assets/src/main.ts" {
		t.Fatalf("GET /assets/src/main.ts through fletch dev = %d %q", code, body)
	}

	stop()
	if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("Vite dev server still listening after stop")
	}
}

// TestDevProxiesViteAssetsOfACLIApp: fletch dev reads the Vite resolver of
// an app that ends main with App.Main and proxies /assets/ to its dev
// server, as it does for an app that calls HandleInspectFlag.
func TestDevProxiesViteAssetsOfACLIApp(t *testing.T) {
	vite := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "vite "+r.URL.Path)
	}))
	defer vite.Close()
	fletchApp(t, map[string]string{"main.go": `package main

import (
	"context"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/assets"
)

func main() {
	app := fletch.New(fletch.WithAssets(assets.Vite(assets.ViteDevServer("` + vite.URL + `"))))
	app.Main(context.Background())
}
`})
	if src, _, err := detectApp(); err != nil || src != cliApp {
		t.Fatalf("detectApp = %v %v, want cliApp", src, err)
	}
	info := appAssets(t.Context(), testLog{t})
	if info.Provider != "vite" || info.Settings["dev_server"] != vite.URL {
		t.Fatalf("assets subsystem of a CLI app = %+v", info)
	}
	s := newDevServer(testLog{t}, (&fakeBuild{}).build, selectAssetPipeline(info, false))
	ts := httptest.NewServer(s)
	defer ts.Close()
	if code, body := get(t, ts.URL+"/assets/qa-vite.js", ""); code != http.StatusOK || body != "vite /assets/qa-vite.js" {
		t.Fatalf("GET /assets/qa-vite.js through fletch dev = %d %q", code, body)
	}
}

// TestDevAssetsFallThroughToTheApp: a path the dev pipeline does not own,
// such as a fingerprinted file the app serves from public/dist, reaches the
// app even when the app has a source directory; a source asset is still
// answered by the pipeline.
func TestDevAssetsFallThroughToTheApp(t *testing.T) {
	for _, src := range []string{"resources", "assets"} {
		t.Run(src, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, src, "css"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, src, "css", "app.css"), []byte("body{color:blue}"), 0o644); err != nil {
				t.Fatal(err)
			}
			s := newDevServer(testLog{t}, (&fakeBuild{}).build, pipeline.New(filepath.Join(dir, src), pipeline.WithoutTailwind(), pipeline.WithDevDir(filepath.Join(dir, "dev"))))
			ts := httptest.NewServer(s)
			t.Cleanup(func() { ts.Close(); s.shutdown() })
			s.rebuild(t.Context())

			code, body := get(t, ts.URL+"/assets/css/app.d13a318a.css", "")
			if code != http.StatusOK || !strings.Contains(body, "asset /assets/css/app.d13a318a.css") {
				t.Fatalf("app-served fingerprinted asset through fletch dev = %d %q", code, body)
			}
			if code, body := get(t, ts.URL+"/assets/css/app.css", ""); code != http.StatusOK || !strings.Contains(body, "color: blue") {
				t.Fatalf("source asset through fletch dev = %d %q", code, body)
			}
		})
	}
}

func TestDevContentChangeReloadsWithoutRebuild(t *testing.T) {
	fb := &fakeBuild{}
	s, ts := newTestDev(t, fb, nil)
	events := sse(t, ts.URL)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	running := current(s)
	builds := fb.n

	s.changed(t.Context(), []string{"content/posts/hello.md"})
	if e := expectEvent(t, events, "reload"); !slices.Equal(e.Paths, []string{"content/posts/hello.md"}) {
		t.Fatalf("reload event %+v", e)
	}
	if current(s) != running || fb.n != builds {
		t.Fatal("a content change rebuilt or restarted the app")
	}

	s.changed(t.Context(), []string{"content/a.md", "main.go"})
	expectEvent(t, events, "reload")
	if fb.n != builds+1 || current(s) == running {
		t.Fatalf("a .go change with content did not rebuild: builds %d", fb.n)
	}
	select {
	case e := <-events:
		t.Fatalf("extra event %+v", e)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestWatchedFileCoversContent(t *testing.T) {
	for rel, want := range map[string]bool{
		"content/posts/a.md": true, "content/data.yaml": true, "content/img/x.png": true,
		"contents/a.md": false, "docs/a.md": false, "main.go": true, "page.crest": true,
	} {
		if watchedFile(rel) != want {
			t.Errorf("watchedFile(%q) = %v, want %v", rel, !want, want)
		}
	}
}

func TestWatcherScanSeesContent(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "content"), 0o755); err != nil {
		t.Fatal(err)
	}
	w := newWatcher(dir)
	if err := os.WriteFile(filepath.Join(dir, "content", "a.md"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := w.scan(); !slices.Equal(got, []string{"content/a.md"}) {
		t.Fatalf("scan = %v", got)
	}
}

func TestWatchedFileCoversResources(t *testing.T) {
	for rel, want := range map[string]bool{
		"resources/css/app.css": true, "resources/js/app.js": true, "resources/gen/x.svg": false, "assets/css/app.css": true,
		"modules/home/views/index.crest": true, "public/dist/x.css": false,
	} {
		if watchedFile(rel) != want {
			t.Errorf("watchedFile(%q) = %v, want %v", rel, !want, want)
		}
	}
}

func (h *eventHub) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// failingStream is an event-stream ResponseWriter whose client went away
// without the request context noticing: writes fail after ok of them.
type failingStream struct {
	header http.Header
	mu     sync.Mutex
	ok     int
}

func (f *failingStream) Header() http.Header { return f.header }
func (f *failingStream) WriteHeader(int)     {}
func (f *failingStream) Flush()              {}
func (f *failingStream) Write(b []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ok == 0 {
		return 0, errors.New("broken pipe")
	}
	f.ok--
	return len(b), nil
}

// TestDevEventsStopOnWriteError: a stream whose writes fail returns and
// unsubscribes at once instead of holding its subscription until the
// request context ends.
func TestDevEventsStopOnWriteError(t *testing.T) {
	for _, ok := range []int{0, 1} {
		t.Run(strconv.Itoa(ok), func(t *testing.T) {
			s := newDevServer(testLog{t}, (&fakeBuild{}).build, nil)
			req := httptest.NewRequest(http.MethodGet, "/_fletch/dev", nil).WithContext(context.Background())
			done := make(chan struct{})
			go func() {
				s.events(&failingStream{header: http.Header{}, ok: ok}, req)
				close(done)
			}()
			waitFor(t, "the stream to subscribe or exit", func() bool {
				select {
				case <-done:
					return true
				default:
					return s.hub.count() == 1
				}
			})
			s.hub.broadcast(devEvent{Type: "reload"})
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("events kept running after a failed write")
			}
			if n := s.hub.count(); n != 0 {
				t.Fatalf("%d subscriptions left after the stream ended", n)
			}
		})
	}
}

// flushFailingStream accepts every write but fails each flush after the
// first ok ones, as a connection does when its buffered bytes hit a closed
// socket.
type flushFailingStream struct {
	header http.Header
	mu     sync.Mutex
	ok     int
}

func (f *flushFailingStream) Header() http.Header         { return f.header }
func (f *flushFailingStream) WriteHeader(int)             {}
func (f *flushFailingStream) Write(b []byte) (int, error) { return len(b), nil }
func (f *flushFailingStream) Flush()                      { _ = f.FlushError() }
func (f *flushFailingStream) FlushError() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ok == 0 {
		return syscall.EPIPE
	}
	f.ok--
	return nil
}

// TestDevEventsStopOnFlushError: a write can succeed into the buffer and
// the flush still fail; the stream must end and unsubscribe then too.
func TestDevEventsStopOnFlushError(t *testing.T) {
	for _, ok := range []int{0, 1} {
		t.Run(strconv.Itoa(ok), func(t *testing.T) {
			s := newDevServer(testLog{t}, (&fakeBuild{}).build, nil)
			req := httptest.NewRequest(http.MethodGet, "/_fletch/dev", nil).WithContext(context.Background())
			done := make(chan struct{})
			go func() {
				s.events(&flushFailingStream{header: http.Header{}, ok: ok}, req)
				close(done)
			}()
			waitFor(t, "the stream to subscribe or exit", func() bool {
				select {
				case <-done:
					return true
				default:
					return s.hub.count() == 1
				}
			})
			s.hub.broadcast(devEvent{Type: "reload"})
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("events kept running after a failed flush")
			}
			if n := s.hub.count(); n != 0 {
				t.Fatalf("%d subscriptions left after the stream ended", n)
			}
		})
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestDevCanceledRequestsLeaveNothingBehind is a fast Back and Forward in a
// browser: requests canceled before the app answers and in the middle of a
// body. None may get an error overlay, hold the app's active count, or
// leave goroutines behind.
func TestDevCanceledRequestsLeaveNothingBehind(t *testing.T) {
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.rebuild(t.Context())
	p := current(s)
	client := &http.Client{Transport: &http.Transport{}}
	if code, _ := get(t, ts.URL+"/", ""); code != http.StatusOK {
		t.Fatalf("warm-up = %d", code)
	}
	settle := func() int {
		client.CloseIdleConnections()
		p.transport.CloseIdleConnections()
		http.DefaultClient.CloseIdleConnections()
		time.Sleep(50 * time.Millisecond)
		return runtime.NumGoroutine()
	}
	base := settle()

	for _, path := range []string{"/slow", "/slow-image"} {
		rec := httptest.NewRecorder()
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		req := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		req.Header.Set("Accept", "text/html")
		s.ServeHTTP(rec, req)
		cancel()
		if rec.Code == http.StatusBadGateway || strings.Contains(rec.Body.String(), "W5000") {
			t.Fatalf("canceled %s got an overlay: %d %q", path, rec.Code, rec.Body.String())
		}
	}

	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			path := []string{"/slow", "/slow-image", "/"}[i%3]
			ctx, cancel := context.WithTimeout(t.Context(), time.Duration(10+i*5)*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+path, nil)
			if resp, err := client.Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()

	waitFor(t, "no active requests on the app", func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.active == 0
	})
	waitFor(t, "goroutines to settle", func() bool { return settle() <= base+2 })
	if code, body := get(t, ts.URL+"/", ""); code != http.StatusOK || !strings.Contains(body, "v=1") {
		t.Fatalf("after canceled requests: %d %q", code, body)
	}
}

func TestDevSignalsIncludeSIGTERM(t *testing.T) {
	if !slices.Contains(devSignals, os.Signal(syscall.SIGTERM)) || !slices.Contains(devSignals, os.Signal(os.Interrupt)) {
		t.Fatalf("devSignals = %v, want SIGTERM and Interrupt", devSignals)
	}
}

// TestDevSIGTERMReapsTheApp runs fletch dev in its own process, sends it
// SIGTERM, and checks the app child it started is gone.
func TestDevSIGTERMReapsTheApp(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGTERM")
	}
	fletchApp(t, map[string]string{"main.go": appMain})
	cmd := exec.Command(os.Args[0], "-test.run=^TestDevSIGTERMReapsTheApp$")
	cmd.Env = append(os.Environ(), "FLETCH_DEV_SIGTERM_HELPER=1")
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = pw
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pw.Close()
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })

	urlCh := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		for sc.Scan() {
			if i := strings.Index(sc.Text(), "http://"); i >= 0 {
				urlCh <- strings.Fields(sc.Text()[i:])[0]
				break
			}
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	var base string
	select {
	case base = <-urlCh:
	case <-time.After(90 * time.Second):
		t.Fatalf("fletch dev printed no URL\n%s", stderr.String())
	}
	if code, body := get(t, base+"/hello", ""); code != 200 || body != "hello" {
		t.Fatalf("GET /hello: %d %q", code, body)
	}
	out, _ := exec.Command("pgrep", "-P", strconv.Itoa(cmd.Process.Pid)).Output()
	children := strings.Fields(string(out))
	if len(children) == 0 {
		t.Fatalf("fletch dev has no app child\n%s", stderr.String())
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exited:
	case <-time.After(20 * time.Second):
		t.Fatalf("fletch dev ignored SIGTERM\n%s", stderr.String())
	}
	for _, c := range children {
		pid, _ := strconv.Atoi(c)
		if syscall.Kill(pid, 0) == nil {
			t.Errorf("app child %d still running after SIGTERM", pid)
		}
	}
}
