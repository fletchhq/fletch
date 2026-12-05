package live

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live/client"
)

// findChrome returns a Chrome or Chromium binary. Without one the test
// skips, except under CI, where ubuntu runners ship google-chrome.
func findChrome(t *testing.T) string {
	t.Helper()

	if p := os.Getenv("FLETCH_CHROME"); p != "" {
		return p
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if runtime.GOOS == "darwin" {
		for _, p := range []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "/Applications/Chromium.app/Contents/MacOS/Chromium"} {
			if _, err := os.Stat(p); err == nil {
				return p
			}
		}
	}
	if os.Getenv("CI") == "true" {
		t.Fatal("CI=true but no Chrome or Chromium binary was found")
	}
	t.Skip("no Chrome or Chromium binary found")
	return ""
}

var devtoolsRE = regexp.MustCompile(`DevTools listening on (ws://\S+)`)

// cdp is a minimal Chrome DevTools Protocol client for one page.
type cdp struct {
	t    *testing.T
	c    *websocket.Conn
	next int
}

func launchChrome(t *testing.T) *cdp {
	t.Helper()

	bin := findChrome(t)
	profileDir, err := os.MkdirTemp("", "fletch-chrome-*")
	if err != nil {
		t.Fatalf("mkdir chrome profile: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "--headless=new", "--disable-gpu", "--no-sandbox", "--no-first-run",
		"--no-default-browser-check", "--remote-debugging-port=0", "--user-data-dir="+profileDir, "about:blank")
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		cancel()
		_ = os.RemoveAll(profileDir)
		t.Fatalf("start %s: %v", bin, err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
		_ = os.RemoveAll(profileDir)
	})

	found := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if m := devtoolsRE.FindStringSubmatch(sc.Text()); m != nil {
				found <- m[1]
			}
		}
	}()
	var browserWS string
	select {
	case browserWS = <-found:
	case <-time.After(30 * time.Second):
		t.Fatal("headless Chrome did not report its DevTools endpoint")
	}
	host := strings.TrimPrefix(browserWS, "ws://")
	host = host[:strings.Index(host, "/")]

	var pageWS string
	for deadline := time.Now().Add(10 * time.Second); pageWS == "" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		res, err := http.Get("http://" + host + "/json/list")
		if err != nil {
			continue
		}
		var targets []struct{ Type, WebSocketDebuggerURL string }
		if err := json.NewDecoder(res.Body).Decode(&targets); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		res.Body.Close()
		for _, tg := range targets {
			if tg.Type == "page" {
				pageWS = tg.WebSocketDebuggerURL
			}
		}
	}
	if pageWS == "" {
		t.Fatal("no page target in headless Chrome")
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dcancel()
	c, _, err := websocket.Dial(dctx, pageWS, nil)
	if err != nil {
		t.Fatalf("dial DevTools: %v", err)
	}
	c.SetReadLimit(16 << 20)
	t.Cleanup(func() { _ = c.CloseNow() })
	return &cdp{t: t, c: c}
}

func (p *cdp) call(method string, params map[string]any) json.RawMessage {
	p.t.Helper()
	p.next++
	id := p.next
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := p.c.Write(ctx, websocket.MessageText, b); err != nil {
		p.t.Fatalf("%s: %v", method, err)
	}
	for {
		_, data, err := p.c.Read(ctx)
		if err != nil {
			p.t.Fatalf("%s: %v", method, err)
		}
		var m struct {
			ID     int
			Result json.RawMessage
			Error  *struct{ Message string }
		}
		_ = json.Unmarshal(data, &m)
		if m.ID != id {
			continue
		}
		if m.Error != nil {
			p.t.Fatalf("%s: %s", method, m.Error.Message)
		}
		return m.Result
	}
}

func (p *cdp) eval(expr string) string {
	p.t.Helper()
	var r struct {
		Result struct{ Value any }
	}
	_ = json.Unmarshal(p.call("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}), &r)
	return fmt.Sprint(r.Result.Value)
}

func (p *cdp) waitFor(what, expr, want string) {
	p.t.Helper()
	var got string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if got = p.eval(expr); got == want {
			return
		}
	}
	p.t.Fatalf("%s: %s = %q, want %q", what, expr, got, want)
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

type browserTopic struct {
	mu  sync.Mutex
	fns []func(string)
}

func (b *browserTopic) Subscribe(ctx context.Context, fn func(string)) (func(), error) {
	b.mu.Lock()
	b.fns = append(b.fns, fn)
	b.mu.Unlock()
	return func() {}, nil
}

func (b *browserTopic) Publish(v string) {
	b.mu.Lock()
	fns := append([]func(string){}, b.fns...)
	b.mu.Unlock()
	for _, fn := range fns {
		fn(v)
	}
}

var counterTpl = func() slot.Template {
	statics := []string{
		`<p id="n"><!--f0-->`,
		`<!--/f0--></p><p id="notes"><!--f1-->`,
		`<!--/f1--></p><input type="hidden" name="n" data-fa="2:value"`,
		`><button id="inc" data-f-click="h0">+</button>`,
	}
	kinds := []slot.SlotKind{slot.Text, slot.Text, slot.Attr}
	names := []string{"", "", "value"}
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}()

type counterView struct {
	N      int
	Notes  []string
	topic  *browserTopic
	mounts *atomic.Int32
}

func (v *counterView) Mount(c *Ctx) error {
	v.mounts.Add(1)
	return Subscribe(c, v.topic, func(c *Ctx, note string) error {
		v.Notes = append(v.Notes, note)
		return nil
	})
}

func (v *counterView) Recover(c *Ctx, r Recovery) error {
	v.N, _ = strconv.Atoi(r.Form("n"))
	return nil
}

func (v *counterView) RenderSlots(*slot.Track) slot.Rendered {
	n := strconv.Itoa(v.N)
	return slot.Rendered{
		Template: counterTpl,
		Dynamic:  map[int]any{0: n, 1: strings.Join(v.Notes, ","), 2: n},
		Handlers: map[string]slot.Handler{"h0": func(context.Context) error { v.N++; return nil }},
	}
}

// urlLog records the URI of every request a test server sees, so a test
// can check that no join, sid, signal, or form value travelled in a URL.
type urlLog struct {
	mu   sync.Mutex
	uris []string
}

func (l *urlLog) wrap(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		l.uris = append(l.uris, r.Method+" "+r.URL.RequestURI())
		l.mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

func (l *urlLog) check(t *testing.T, secrets ...string) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.uris) == 0 {
		t.Fatal("no requests recorded")
	}
	for _, u := range l.uris {
		bad := strings.ContainsAny(u, "?#") || strings.Contains(u, "f-join")
		for _, s := range secrets {
			bad = bad || s != "" && strings.Contains(u, s)
		}
		if bad {
			t.Errorf("request URL carries session or recovery data: %s", u)
		}
	}
}

// TestBrowserSSEFallback loads a Live page in headless Chrome with
// WebSocket upgrades refused, so the runtime falls back to SSE+POST, then
// drops the connection to check replay and, after eviction, remount with
// Recover.
func TestBrowserSSEFallback(t *testing.T) {
	findChrome(t)
	topic := &browserTopic{}
	var mounts atomic.Int32
	lh := New(func() Component { return &counterView{topic: topic, mounts: &mounts} }, WithGrace(time.Minute))
	var wsAttempts, sseStreams atomic.Int32
	var blockSSE atomic.Bool
	mux := http.NewServeMux()
	mux.Handle(client.Path(), client.Handler())
	mux.Handle("/page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			wsAttempts.Add(1)
			http.Error(w, "websocket blocked by test", http.StatusForbidden)
			return
		}
		if isEventStream(r) {
			if r.Method != http.MethodPost {
				t.Errorf("SSE stream opened with %s, want POST", r.Method)
			}
			if blockSSE.Load() {
				http.Error(w, "offline", http.StatusServiceUnavailable)
				return
			}
			sseStreams.Add(1)
		}
		lh.ServeHTTP(w, r)
	}))
	var urls urlLog
	srv := httptest.NewServer(urls.wrap(mux))
	t.Cleanup(srv.Close)
	// Chrome is closed first, so no stream is open when the server closes.
	page := launchChrome(t)

	page.call("Page.navigate", map[string]any{"url": srv.URL + "/page"})
	page.waitFor("dead render", `document.querySelector("#n")?.textContent`, "0")
	sid := page.eval(`document.querySelector("[data-f-live]").dataset.fSid`)
	waitUntil(t, "the runtime to fall back to SSE", func() bool { return sseStreams.Load() == 1 && lh.Stats().Active == 1 })
	topic.Publish("ready")
	page.waitFor("SSE open and diff received by browser", `document.querySelector("#notes").textContent`, "ready")
	for range 3 {
		page.eval(`document.querySelector("#inc").click()`)
	}
	page.waitFor("clicks over SSE+POST", `document.querySelector("#n").textContent`, "3")
	page.waitFor("hidden input value", `document.querySelector("input[name=n]").value`, "3")

	disconnect := func() {
		blockSSE.Store(true)
		srv.CloseClientConnections()
		waitUntil(t, "the session to detach", func() bool { return lh.Stats().Detached == 1 })
	}

	// Disconnect, publish while detached, reconnect: the missed diff replays.
	disconnect()
	topic.Publish("offline")
	blockSSE.Store(false)
	page.waitFor("replayed diff", `document.querySelector("#notes").textContent`, "ready,offline")
	page.eval(`document.querySelector("#inc").click()`)
	page.waitFor("click after reconnect", `document.querySelector("#n").textContent`, "4")
	if n := mounts.Load(); n != 1 {
		t.Fatalf("Mount ran %d times before eviction, want once", n)
	}

	// Disconnect and evict: the reconnect remounts and Recover restores the count.
	disconnect()
	lh.mu.Lock()
	var all []*session
	for _, s := range lh.sessions {
		all = append(all, s)
	}
	lh.mu.Unlock()
	for _, s := range all {
		lh.end(s, SessionEvict)
	}
	blockSSE.Store(false)
	waitUntil(t, "a remount after eviction", func() bool { return mounts.Load() == 2 })
	page.waitFor("recovered count", `document.querySelector("#n").textContent`, "4")
	page.eval(`document.querySelector("#inc").click()`)
	page.waitFor("click after remount", `document.querySelector("#n").textContent`, "5")
	if st := lh.Stats(); st.Evictions != 1 || st.Active != 1 {
		t.Fatalf("stats = %+v", st)
	}
	if n := wsAttempts.Load(); n != 1 {
		t.Fatalf("WebSocket attempts = %d, want 1 before the runtime switched to SSE", n)
	}
	if n := sseStreams.Load(); n < 3 {
		t.Fatalf("SSE streams = %d, want at least 3", n)
	}
	urls.check(t, sid, "offline")
}

// TestBrowserExplicitSSE: with TransportSSE the dead render tells the
// runtime to use SSE+POST, so it never tries a WebSocket.
func TestBrowserExplicitSSE(t *testing.T) {
	findChrome(t)
	topic := &browserTopic{}
	var mounts atomic.Int32
	lh := New(func() Component { return &counterView{topic: topic, mounts: &mounts} }, WithTransport(TransportSSE))
	var wsAttempts atomic.Int32
	mux := http.NewServeMux()
	mux.Handle(client.Path(), client.Handler())
	mux.Handle("/page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			wsAttempts.Add(1)
		}
		lh.ServeHTTP(w, r)
	}))
	var urls urlLog
	srv := httptest.NewServer(urls.wrap(mux))
	t.Cleanup(srv.Close)
	page := launchChrome(t)

	page.call("Page.navigate", map[string]any{"url": srv.URL + "/page"})
	page.waitFor("dead render", `document.querySelector("#n")?.textContent`, "0")
	sid := page.eval(`document.querySelector("[data-f-live]").dataset.fSid`)
	waitUntil(t, "the SSE stream to attach", func() bool {
		lh.mu.Lock()
		defer lh.mu.Unlock()
		return len(lh.streams) == 1
	})
	topic.Publish("ready")
	page.waitFor("SSE open and diff received by browser", `document.querySelector("#notes").textContent`, "ready")
	page.eval(`document.querySelector("#inc").click()`)
	page.waitFor("click over SSE+POST", `document.querySelector("#n").textContent`, "1")
	if n := wsAttempts.Load(); n != 0 {
		t.Fatalf("WebSocket attempts = %d, want none in SSE mode", n)
	}
	urls.check(t, sid)
}

// TestBrowserSSEWithCSRF puts a CSRF check in front of a Live page: every
// POST needs the X-CSRF-Token header that matches the token on the root.
func TestBrowserSSEWithCSRF(t *testing.T) {
	findChrome(t)
	topic := &browserTopic{}
	var mounts atomic.Int32
	lh := New(func() Component { return &counterView{topic: topic, mounts: &mounts} },
		WithTransport(TransportSSE), WithCSRFToken(func(*http.Request) string { return `t"ok` }))
	var refused, posts atomic.Int32
	mux := http.NewServeMux()
	mux.Handle(client.Path(), client.Handler())
	mux.Handle("/page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			if r.Header.Get("X-CSRF-Token") != `t"ok` {
				refused.Add(1)
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			posts.Add(1)
		}
		lh.ServeHTTP(w, r)
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	page := launchChrome(t)

	page.call("Page.navigate", map[string]any{"url": srv.URL + "/page"})
	page.waitFor("dead render", `document.querySelector("#n")?.textContent`, "0")
	topic.Publish("ready")
	page.waitFor("SSE join through CSRF", `document.querySelector("#notes").textContent`, "ready")
	page.eval(`document.querySelector("#inc").click()`)
	page.waitFor("event POST through CSRF", `document.querySelector("#n").textContent`, "1")
	if n := refused.Load(); n != 0 {
		t.Fatalf("CSRF refused %d runtime POSTs", n)
	}
	if n := posts.Load(); n < 2 {
		t.Fatalf("POSTs = %d, want the join and an event", n)
	}
}
