package runner

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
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

var devtoolsRE = regexp.MustCompile(`DevTools listening on ws://([^/\s]+)/`)

// chrome is a headless browser driven over its DevTools HTTP and per-tab
// WebSocket endpoints.
type chrome struct {
	t    *testing.T
	host string
}

func launchChrome(t *testing.T) *chrome {
	t.Helper()

	bin := findChrome(t)
	profile := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "--headless=new", "--disable-gpu", "--no-sandbox", "--no-first-run",
		"--no-default-browser-check", "--remote-debugging-port=0", "--user-data-dir="+profile, "about:blank")
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start %s: %v", bin, err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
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
	select {
	case host := <-found:
		return &chrome{t: t, host: host}
	case <-time.After(30 * time.Second):
		t.Fatal("headless Chrome did not report its DevTools endpoint")
		return nil
	}
}

type tab struct {
	t    *testing.T
	id   string
	c    *websocket.Conn
	next int
}

func (b *chrome) open(url string) *tab {
	b.t.Helper()
	req, _ := http.NewRequest(http.MethodPut, "http://"+b.host+"/json/new?"+url, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		b.t.Fatalf("new tab: %v", err)
	}
	defer resp.Body.Close()
	var target struct{ ID, WebSocketDebuggerURL string }
	if err := json.NewDecoder(resp.Body).Decode(&target); err != nil {
		b.t.Fatalf("new tab: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, target.WebSocketDebuggerURL, nil)
	if err != nil {
		b.t.Fatalf("dial tab: %v", err)
	}
	c.SetReadLimit(16 << 20)
	b.t.Cleanup(func() { _ = c.CloseNow() })
	return &tab{t: b.t, id: target.ID, c: c}
}

func (b *chrome) close(tb *tab) {
	b.t.Helper()
	_ = tb.c.CloseNow()
	resp, err := http.Get("http://" + b.host + "/json/close/" + tb.id)
	if err != nil {
		b.t.Fatalf("close tab: %v", err)
	}
	resp.Body.Close()
}

func (tb *tab) call(method string, params map[string]any) json.RawMessage {
	tb.t.Helper()
	tb.next++
	id := tb.next
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tb.c.Write(ctx, websocket.MessageText, b); err != nil {
		tb.t.Fatalf("%s: %v", method, err)
	}
	for {
		_, data, err := tb.c.Read(ctx)
		if err != nil {
			tb.t.Fatalf("%s: %v", method, err)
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
			tb.t.Fatalf("%s: %s", method, m.Error.Message)
		}
		return m.Result
	}
}

func (tb *tab) eval(expr string) string {
	tb.t.Helper()
	var r struct {
		Result struct{ Value any }
	}
	_ = json.Unmarshal(tb.call("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}), &r)
	return fmt.Sprint(r.Result.Value)
}

func (tb *tab) waitFor(what, expr, want string) {
	tb.t.Helper()
	var got string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if got = tb.eval(expr); got == want {
			return
		}
	}
	tb.t.Fatalf("%s: %s = %q, want %q", what, expr, got, want)
}

// TestDevClientSharesOneStream opens more tabs on one HTTP/1.1 origin than
// Chrome has sockets for it. With a stream per tab the seventh page never
// loads; with one shared stream every tab loads, gets every event, and the
// stream moves to another tab when its holder closes or navigates away.
func TestDevClientSharesOneStream(t *testing.T) {
	findChrome(t)
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.rebuild(t.Context())
	b := launchChrome(t)
	has := func(text string) string {
		return `document.readyState === "complete" && document.body.innerText.includes("` + text + `")`
	}

	var tabs []*tab
	for i := range 8 {
		tb := b.open(ts.URL + "/")
		tb.waitFor(fmt.Sprintf("tab %d to load", i+1), has("v=1"), "true")
		tabs = append(tabs, tb)
	}
	waitFor(t, "the shared event stream", func() bool { return s.hub.count() == 1 })
	time.Sleep(300 * time.Millisecond)
	if n := s.hub.count(); n != 1 {
		t.Fatalf("%d event streams open for 8 tabs, want 1", n)
	}

	s.hub.broadcast(devEvent{Type: "statics", Patches: []textPatch{{From: "v=1", To: "v=one"}}})
	for i, tb := range tabs {
		tb.waitFor(fmt.Sprintf("tab %d to get the relayed event", i+1), has("v=one"), "true")
	}

	b.close(tabs[0])
	tabs = tabs[1:]
	waitFor(t, "another tab to take the stream over", func() bool {
		s.hub.broadcast(devEvent{Type: "statics", Patches: []textPatch{{From: "v=one", To: "v=two"}}})
		return tabs[len(tabs)-1].eval(has("v=two")) == "true"
	})
	for i, tb := range tabs {
		tb.waitFor(fmt.Sprintf("tab %d after the takeover", i+2), has("v=two"), "true")
	}
	if n := s.hub.count(); n != 1 {
		t.Fatalf("%d event streams after the takeover, want 1", n)
	}

	for _, tb := range tabs {
		tb.eval("window.__stale = true")
	}
	s.hub.broadcast(devEvent{Type: "reload"})
	for i, tb := range tabs {
		tb.waitFor(fmt.Sprintf("tab %d to reload", i+2), `window.__stale === undefined && `+has("v=1"), "true")
	}
	waitFor(t, "one stream after the reload", func() bool { return s.hub.count() == 1 })

	for _, tb := range tabs[1:] {
		b.close(tb)
	}
	last := tabs[0]
	waitFor(t, "the last tab to hold the stream", func() bool { return s.hub.count() == 1 })
	last.call("Page.navigate", map[string]any{"url": ts.URL + "/slow"})
	last.waitFor("navigation away", `location.pathname`, "/slow")
	waitFor(t, "the stream to close when its tab navigated away", func() bool { return s.hub.count() == 0 })
	last.eval("history.back()")
	last.waitFor("Back", has("v=1"), "true")
	waitFor(t, "the stream to come back after Back", func() bool { return s.hub.count() == 1 })
}

// TestDevClientLoadingTabGetsRelayedEvents: a tab whose image is still
// loading has not started its stream yet, but must already hear the events
// the stream holder relays, or it stays stale.
func TestDevClientLoadingTabGetsRelayedEvents(t *testing.T) {
	findChrome(t)
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.rebuild(t.Context())
	b := launchChrome(t)

	leader := b.open(ts.URL + "/")
	leader.waitFor("the leader to load", `document.readyState === "complete" && document.body.innerText.includes("v=1")`, "true")
	waitFor(t, "the leader's stream", func() bool { return s.hub.count() == 1 })

	loading := b.open(ts.URL + "/loading")
	loading.waitFor("the loading tab to run the dev client", `window.__fletchDev === true && document.body.innerText.includes("v=1")`, "true")
	if state := loading.eval("document.readyState"); state == "complete" {
		t.Fatal("the loading tab finished loading; its image should still hang")
	}

	s.hub.broadcast(devEvent{Type: "statics", Patches: []textPatch{{From: "v=1", To: "v=one"}}})
	leader.waitFor("the leader to get the event", `document.body.innerText.includes("v=one")`, "true")
	loading.waitFor("the loading tab to get the relayed event", `document.readyState !== "complete" && document.body.innerText.includes("v=one")`, "true")
	if n := s.hub.count(); n != 1 {
		t.Fatalf("%d event streams open, want 1", n)
	}
}

// TestDevClientForwardsBrowserLogs: console calls, an uncaught error, and
// an unhandled rejection on a page fletch dev served reach the
// browser_logs ring, and the console still prints.
func TestDevClientForwardsBrowserLogs(t *testing.T) {
	findChrome(t)
	s, ts := newTestDev(t, &fakeBuild{}, nil)
	s.rebuild(t.Context())
	b := launchChrome(t)
	tb := b.open(ts.URL + "/")
	tb.waitFor("the page to load", `document.readyState === "complete" && window.__fletchDev === true`, "true")
	tb.eval(`console.warn("careful", {n: 1}); console.error(new Error("bad thing")); console.log("plain");
		setTimeout(() => { throw new Error("uncaught boom"); }, 0);
		Promise.reject(new Error("rejected promise")); "ok"`)

	var got []browserLog
	waitFor(t, "four browser logs", func() bool {
		got = s.browser.filter(100, logFilter{})
		return len(got) >= 5
	})
	want := []struct{ kind, level, message string }{
		{"console", "warn", `careful {"n":1}`},
		{"console", "error", "Error: bad thing"},
		{"console", "info", "plain"},
	}
	for _, w := range want {
		if !slices.ContainsFunc(got, func(e browserLog) bool { return e.Kind == w.kind && e.Level == w.level && e.Message == w.message }) {
			t.Errorf("missing %+v in %+v", w, got)
		}
	}
	if !slices.ContainsFunc(got, func(e browserLog) bool {
		return e.Kind == "error" && strings.Contains(e.Message, "uncaught boom") && e.Source != "" && strings.Contains(e.Stack, "uncaught boom")
	}) {
		t.Errorf("uncaught error missing: %+v", got)
	}
	if !slices.ContainsFunc(got, func(e browserLog) bool {
		return e.Kind == "unhandledrejection" && e.Message == "rejected promise" && strings.HasPrefix(e.URL, ts.URL)
	}) {
		t.Errorf("unhandled rejection missing: %+v", got)
	}
}
