package fletch_test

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
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/crest/slot"
	alpinert "github.com/fletchhq/fletch/elements/alpine/rt"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/router/secure"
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
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, bin, "--headless=new", "--disable-gpu", "--no-sandbox", "--no-first-run",
		"--no-default-browser-check", "--remote-debugging-port=0", "--user-data-dir="+t.TempDir(), "about:blank")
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

// recordProblems makes every page the browser loads record CSP violations
// and Alpine's console errors and warnings in window.problems.
func (p *cdp) recordProblems() {
	p.call("Page.enable", nil)
	p.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
window.problems = [];
document.addEventListener("securitypolicyviolation", (e) => problems.push("csp " + e.violatedDirective + " " + e.blockedURI));
for (const k of ["warn", "error"]) {
  const orig = console[k];
  console[k] = (...a) => { problems.push(k + " " + a.map(String).join(" ")); orig.apply(console, a); };
}
window.addEventListener("error", (e) => problems.push("error " + e.message));
`})
}

func (p *cdp) noProblems() {
	p.t.Helper()
	if got := p.eval(`JSON.stringify(window.problems)`); got != "[]" {
		p.t.Fatalf("page problems: %s", got)
	}
}

func tpl(kinds []slot.SlotKind, statics ...string) slot.Template {
	names := make([]string, len(kinds))
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}

var (
	bridgeTpl = tpl([]slot.SlotKind{slot.Text, slot.Block, slot.Block, slot.List},
		`<p id="count"><!--f0-->`,
		`<!--/f0--></p><p id="open" data-f-text="[[&#34;g&#34;,0]]"></p>`+
			`<button id="live-toggle" data-f-click-op="[[&#34;g&#34;,0],[&#34;!&#34;],[&#34;s&#34;,0]]">t</button>`+
			`<div id="ui" x-data="ui"><button id="a-toggle" @click="toggle">a</button><b id="a-open" x-text="label"></b><b id="a-echo" x-text="echoed"></b></div>`+
			`<div id="inline" x-data="{ open: $fletch.signal('open') }"><b id="i-open" x-text="open"></b></div>`+
			`<section id="block"><!--f1-->`,
		`<!--/f1--></section><section id="keep"><!--f2-->`,
		`<!--/f2--></section><ul id="rows"><!--f3-->`,
		`<!--/f3--></ul>`)
	panelTpl = tpl(nil, `<div id="panel" x-data="panel"><b id="panel-hits" x-text="hits"></b></div>`)
	keptA    = tpl(nil, `<div id="kept" data-f-ignore x-data="kept"><b id="kept-n" x-text="n"></b><button id="kept-inc" @click="inc">+</button></div><i id="variant">A</i>`)
	keptB    = tpl(nil, `<div id="kept" data-f-ignore x-data="kept"><b id="kept-n" x-text="n"></b><button id="kept-inc" @click="inc">+</button></div><i id="variant">B</i>`)
	rowTpl   = tpl([]slot.SlotKind{slot.Text}, `<li x-data="row"><span class="k"><!--f0-->`, `<!--/f0--></span></li>`)
)

// bridgeView answers $fletch pushes: every event but echo and fail ends
// with PushEvent("ping") in the same frame as its diff.
type bridgeView struct {
	Open     live.Local[bool]
	n        int
	show     bool
	variantB bool
	rows     []string
	// stall, when set, makes the "stall" event block until it is closed,
	// after a send on stalled.
	stall, stalled chan struct{}
}

func (v *bridgeView) Mount(*live.Ctx) error      { return nil }
func (v *bridgeView) CrestSignals() []any        { return []any{&v.Open} }
func (v *bridgeView) CrestSignalNames() []string { return []string{"Open"} }
func (v *bridgeView) RenderSlots(*slot.Track) slot.Rendered {
	var block *slot.Rendered
	if v.show {
		block = &slot.Rendered{Template: panelTpl}
	}
	keep := &slot.Rendered{Template: keptA}
	if v.variantB {
		keep.Template = keptB
	}
	items := make([]slot.Item, len(v.rows))
	for i, k := range v.rows {
		items[i] = slot.Item{Key: k, Dynamic: map[int]any{0: k}}
	}
	return slot.Rendered{
		Template: bridgeTpl,
		Dynamic:  map[int]any{0: strconv.Itoa(v.n), 1: block, 2: keep, 3: &slot.Keyed{Template: rowTpl, Items: items}},
		Signals:  map[int]any{0: v.Open.Get()},
	}
}

func (v *bridgeView) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	v.n++
	switch name {
	case "echo":
		var x any
		_ = json.Unmarshal(payload, &x)
		return c.PushEvent("echo", x)
	case "fail":
		return errors.New("boom")
	case "stall":
		v.stalled <- struct{}{}
		<-v.stall
	case "open":
		v.Open.Set(true)
	case "show":
		v.show = true
	case "hide":
		v.show = false
	case "variant":
		v.variantB = !v.variantB
	case "rows":
		v.rows = nil
		_ = json.Unmarshal(payload, &v.rows)
	}
	return c.PushEvent("ping", v.n)
}

// bridgeComponents registers the page's Alpine components; it runs inline
// with the request's nonce, before the deferred Alpine scripts.
const bridgeComponents = `
window.t = { pings: 0, uiPings: 0, panelInits: 0, panelDestroys: 0, keptInits: 0, keptDestroys: 0, rowInits: {}, rowPings: {}, rowDestroys: {} };
const bump = (m, k) => { m[k] = (m[k] || 0) + 1; };
document.addEventListener("alpine:init", () => {
  Alpine.data("ui", function () {
    return {
      open: this.$fletch.signal("Open"),
      echoed: "",
      get label() { return this.open ? "yes" : "no"; },
      toggle() { this.open = !this.open; },
      init() {
        window.fx = this.$fletch;
        this.$fletch.on("echo", (d) => { this.echoed = String(d.x); });
        this.$fletch.on("ping", () => { t.uiPings++; });
      },
    };
  });
  Alpine.data("panel", function () {
    return {
      hits: 0,
      init() { t.panelInits++; this.$fletch.on("ping", () => { this.hits++; t.pings++; }); },
      destroy() { t.panelDestroys++; },
    };
  });
  Alpine.data("kept", function () {
    return { n: 0, inc() { this.n++; }, init() { t.keptInits++; }, destroy() { t.keptDestroys++; } };
  });
  Alpine.data("row", function () {
    return {
      k: "",
      init() {
        const k = this.$el.querySelector(".k").textContent;
        this.k = k;
        bump(t.rowInits, k);
        this.$fletch.on("ping", () => bump(t.rowPings, k));
      },
      destroy() { bump(t.rowDestroys, this.k); },
    };
  });
});
`

// serveAlpineApp serves view at /page from a Fletch app built with
// WithAlpine(opts...), behind the router/secure middleware with csp. The
// layout loads head (an inline script, with the nonce) and then
// <f:alpine mode=mode />, as alpinert.Tags.
func serveAlpineApp(t *testing.T, csp map[string][]string, mode, head string, view func() live.Component, opts ...alpine.Option) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(alpineHandler(csp, mode, head, view, nil, opts...))
	t.Cleanup(srv.Close)
	return srv
}

func alpineHandler(csp map[string][]string, mode, head string, view func() live.Component, lopts []live.Option, opts ...alpine.Option) http.Handler {
	layout := func(w io.Writer, r *http.Request, root []byte) error {
		_, _ = io.WriteString(w, `<!doctype html><html><head><meta charset="utf-8"><script nonce="`+secure.Nonce(r.Context())+`">`+head+`</script>`)
		if err := alpinert.Tags(mode).Render(r.Context(), w); err != nil {
			return err
		}
		_, _ = io.WriteString(w, `</head><body>`)
		_, _ = w.Write(root)
		_, err := io.WriteString(w, `</body></html>`)
		return err
	}
	app := fletch.New(fletch.WithAlpine(opts...), fletch.WithRoutes(func(r *router.Router) {
		fletch.MountLive(r, "page", "/page", view, append([]live.Option{live.WithLayout(layout)}, lopts...)...)
	}))
	cfg := secure.Default()
	cfg.CSP = csp
	return secure.New(cfg)(app.Handler())
}

// TestBrowserAlpineCSPBridge loads a Live page that uses @alpinejs/csp
// under the strict default CSP (script-src 'self' plus the nonce, no
// 'unsafe-eval') and drives every part of the $fletch bridge.
func TestBrowserAlpineCSPBridge(t *testing.T) {
	findChrome(t)
	srv := serveAlpineApp(t, secure.Default().CSP, "", bridgeComponents, func() live.Component { return &bridgeView{} })
	page := launchChrome(t)
	page.recordProblems()
	page.call("Page.navigate", map[string]any{"url": srv.URL + "/page"})

	page.waitFor("Alpine.data ran under strict CSP", `document.querySelector("#a-open")?.textContent`, "no")
	page.waitFor("inline object x-data in the CSP build", `document.querySelector("#i-open")?.textContent`, "false")
	page.waitFor("Live connected", `String(!!document.querySelector("[data-f-live]").fletch)`, "true")

	// push reaches HandleEvent, and on receives the view's PushEvent.
	page.eval(`fx.push("echo", { x: 7 })`)
	page.waitFor("$fletch.on got the PushEvent", `document.querySelector("#a-echo").textContent`, "7")
	page.waitFor("HandleEvent ran", `document.querySelector("#count").textContent`, "1")

	// call resolves after its diff is applied and rejects with the error.
	page.eval(`fx.call("echo", { x: 8 }).then(() => { window.called = document.querySelector("#count").textContent; })`)
	page.waitFor("$fletch.call resolved after the diff", `String(window.called)`, "2")
	page.eval(`fx.call("fail").catch((e) => { window.failed = e.code + ":" + e.message; })`)
	page.waitFor("$fletch.call rejected", `String(window.failed)`, "W6005:action failed")

	// signal: Alpine to Live, Live to Alpine, server to Alpine.
	page.eval(`document.querySelector("#a-toggle").click()`)
	page.waitFor("Alpine write reached the Live signal", `document.querySelector("#open").textContent`, "true")
	page.waitFor("entangled sibling component", `document.querySelector("#i-open").textContent`, "true")
	page.eval(`document.querySelector("#live-toggle").click()`)
	page.waitFor("Live op reached Alpine", `document.querySelector("#a-open").textContent`, "no")
	page.eval(`fx.push("open")`)
	page.waitFor("server Set reached Alpine", `document.querySelector("#a-open").textContent`, "yes")

	// patchSlot: a component inserted by a diff hears that diff's event;
	// one removed by a diff does not, and is destroyed.
	page.eval(`fx.push("show")`)
	page.waitFor("panel initialized before its frame's events", `document.querySelector("#panel-hits")?.textContent + "/" + t.pings + "/" + t.panelInits`, "1/1/1")
	uiPings := page.eval(`String(t.uiPings)`)
	page.eval(`fx.push("hide")`)
	page.waitFor("hide frame handled", `String(t.uiPings)`, strconv.Itoa(atoi(t, uiPings)+1))
	page.waitFor("panel destroyed before its frame's events", `String(!!document.querySelector("#panel")) + "/" + t.pings + "/" + t.panelDestroys`, "false/1/1")
	page.eval(`fx.push("show")`)
	page.waitFor("panel re-initialized fresh", `document.querySelector("#panel-hits")?.textContent + "/" + t.panelInits`, "1/2")

	// data-f-ignore: a kept component keeps its Alpine state across a
	// template change around it.
	page.eval(`document.querySelector("#kept-inc").click(); document.querySelector("#kept-inc").click()`)
	page.waitFor("kept counter", `document.querySelector("#kept-n").textContent`, "2")
	page.eval(`fx.push("variant")`)
	page.waitFor("block re-rendered", `document.querySelector("#variant").textContent`, "B")
	page.waitFor("kept component untouched", `document.querySelector("#kept-n").textContent + "/" + t.keptInits + "/" + t.keptDestroys`, "2/1/0")

	// patchList: new rows initialize in time for the frame's event; a
	// removed row is destroyed before it; moved rows keep their state.
	page.eval(`fx.push("rows", ["a", "b", "c"])`)
	page.waitFor("rows initialized", `JSON.stringify([t.rowInits, t.rowPings])`, `[{"a":1,"b":1,"c":1},{"a":1,"b":1,"c":1}]`)
	page.eval(`fx.push("rows", ["c", "a"])`)
	page.waitFor("rows patched", `[...document.querySelectorAll("#rows .k")].map((e) => e.textContent).join()`, "c,a")
	page.waitFor("removed row torn down, moved rows kept", `JSON.stringify([t.rowInits, t.rowPings, t.rowDestroys])`, `[{"a":1,"b":1,"c":1},{"a":2,"b":1,"c":2},{"b":1}]`)

	// on's listeners went away with their components: one more ping
	// reaches only the ui, the current panel, and rows a and c.
	before := page.eval(`JSON.stringify([t.uiPings, t.pings, t.rowPings])`)
	page.eval(`fx.push("tick")`)
	var b struct {
		UI, Panel int
		Rows      map[string]int
	}
	var raw []json.RawMessage
	if err := json.Unmarshal([]byte(before), &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if err := json.Unmarshal(raw[0], &b.UI); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if err := json.Unmarshal(raw[1], &b.Panel); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if err := json.Unmarshal(raw[2], &b.Rows); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	page.waitFor("tick handled", `String(t.uiPings)`, strconv.Itoa(b.UI+1))
	page.waitFor("no leaked listeners", `JSON.stringify([t.pings, t.rowPings])`,
		fmt.Sprintf(`[%d,{"a":%d,"b":%d,"c":%d}]`, b.Panel+1, b.Rows["a"]+1, b.Rows["b"], b.Rows["c"]+1))
	page.noProblems()
}

// holdConnect holds every WebSocket upgrade and SSE join until release is
// closed, and records the connections the WebSocket handler hijacks.
type holdConnect struct {
	h       http.Handler
	release chan struct{}
	held    chan struct{}
	conns   chan net.Conn
}

func (hc *holdConnect) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws := strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
	if !ws && !(r.Method == http.MethodPost && strings.Contains(r.Header.Get("Accept"), "text/event-stream")) {
		hc.h.ServeHTTP(w, r)
		return
	}
	select {
	case hc.held <- struct{}{}:
	default:
	}
	select {
	case <-hc.release:
	case <-r.Context().Done():
		return
	}
	hc.h.ServeHTTP(&hijackRecorder{w, hc.conns}, r)
}

type hijackRecorder struct {
	http.ResponseWriter
	conns chan net.Conn
}

func (h *hijackRecorder) Unwrap() http.ResponseWriter { return h.ResponseWriter }
func (h *hijackRecorder) Flush()                      { http.NewResponseController(h.ResponseWriter).Flush() }
func (h *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(h.ResponseWriter).Hijack()
	if err == nil {
		select {
		case h.conns <- c:
		default:
		}
	}
	return c, rw, err
}

func recv(t *testing.T, what string, ch chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestBrowserAlpineCallBeforeConnect calls $fletch.call and $fletch.push
// while the Live transport is still connecting: they wait, go out in order
// once it opens, and the call resolves. A call in flight when the
// transport drops rejects with W6014.
func TestBrowserAlpineCallBeforeConnect(t *testing.T) {
	findChrome(t)
	for _, tc := range []struct {
		name string
		mode live.TransportMode
	}{{"websocket", live.TransportAuto}, {"sse", live.TransportSSE}} {
		t.Run(tc.name, func(t *testing.T) {
			stall, stalled := make(chan struct{}), make(chan struct{}, 1)
			hc := &holdConnect{release: make(chan struct{}), held: make(chan struct{}, 1), conns: make(chan net.Conn, 8)}
			hc.h = alpineHandler(secure.Default().CSP, "", bridgeComponents, func() live.Component {
				return &bridgeView{stall: stall, stalled: stalled}
			}, []live.Option{live.WithTransport(tc.mode)})
			srv := httptest.NewServer(hc)
			t.Cleanup(srv.Close)
			release := sync.OnceFunc(func() { close(hc.release) })
			t.Cleanup(func() { close(stall); release() })

			page := launchChrome(t)
			page.recordProblems()
			page.call("Page.navigate", map[string]any{"url": srv.URL + "/page"})
			recv(t, "the held connect", hc.held)
			page.waitFor("Alpine ready", `String(!!window.fx)`, "true")

			page.eval(`window.res = [];
fx.call("echo", { x: 41 }).then(() => res.push("ok " + document.querySelector("#count").textContent), (e) => res.push("err " + e.code + ":" + e.message));
fx.push("open")`)
			time.Sleep(300 * time.Millisecond)
			if got := page.eval(`JSON.stringify(res) + document.querySelector("#count").textContent`); got != "[]0" {
				t.Fatalf("before connect: res+count = %q, want []0", got)
			}

			// The queue holds 32 events; a call past that rejects at once.
			page.eval(`for (let i = 0; i < 30; i++) fx.push("pad");
fx.call("over").then(() => res.push("over ok"), (e) => res.push("over " + e.code + ":" + e.message))`)
			page.waitFor("33rd call rejected before connect", `JSON.stringify(res)`, `["over W6014:too many events before connect"]`)

			release()
			page.waitFor("call resolved once connected", `JSON.stringify(res)`, `["over W6014:too many events before connect","ok 1"]`)
			page.waitFor("call payload reached HandleEvent", `document.querySelector("#a-echo").textContent`, "41")
			page.waitFor("queued events reached the server in order", `document.querySelector("#count").textContent + "/" + document.querySelector("#a-open").textContent`, "32/yes")
			page.noProblems()

			page.eval(`fx.call("stall").then(() => res.push("stall ok"), (e) => res.push("stall " + e.code + ":" + e.message))`)
			recv(t, "the stalled event", stalled)
			for len(hc.conns) > 0 {
				(<-hc.conns).Close()
			}
			srv.CloseClientConnections()
			page.waitFor("in-flight call rejected on disconnect", `JSON.stringify(res)`, `["over W6014:too many events before connect","ok 1","stall W6014:connection lost"]`)
		})
	}
}

func atoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("not a number: %q", s)
	}
	return n
}

type standardView struct {
	Open live.Local[bool]
}

func (v *standardView) Mount(*live.Ctx) error      { return nil }
func (v *standardView) CrestSignals() []any        { return []any{&v.Open} }
func (v *standardView) CrestSignalNames() []string { return []string{"Open"} }
func (v *standardView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: standardTpl, Signals: map[int]any{0: v.Open.Get()}}
}
func (v *standardView) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	return c.PushEvent("echo", map[string]string{"name": name})
}

var standardTpl = tpl(nil, `<div id="std" x-data="{ open: false, got: '', synced: $fletch.signal('Open') }" x-init="$fletch.on('echo', (d) => got = d.name)">`+
	`<button id="toggle" @click="open = !open; synced = open; $fletch.push('hello', {})">t</button>`+
	`<b id="state" x-text="open ? 'open' : 'closed'"></b><b id="got" x-text="got"></b></div>`+
	`<p id="live" data-f-text="[[&#34;g&#34;,0]]"></p>`)

// TestBrowserAlpineStandard opts in to the standard build: inline
// JavaScript in x-data and @click works when the CSP allows
// 'unsafe-eval', and the same page under the strict default CSP is blocked.
func TestBrowserAlpineStandard(t *testing.T) {
	findChrome(t)
	relaxed := secure.Default().CSP
	relaxed["script-src"] = []string{"'self'", secure.NonceSource, "'unsafe-eval'"}
	srv := serveAlpineApp(t, relaxed, "", "", func() live.Component { return &standardView{} }, alpine.Standard())
	page := launchChrome(t)
	page.recordProblems()
	page.call("Page.navigate", map[string]any{"url": srv.URL + "/page"})
	page.waitFor("standard Alpine evaluated x-data", `document.querySelector("#state")?.textContent`, "closed")
	page.waitFor("Live connected", `String(!!document.querySelector("[data-f-live]").fletch)`, "true")
	page.eval(`document.querySelector("#toggle").click()`)
	page.waitFor("inline @click", `document.querySelector("#state").textContent`, "open")
	page.waitFor("$fletch.signal with standard Alpine", `document.querySelector("#live").textContent`, "true")
	page.waitFor("$fletch.push and $fletch.on with standard Alpine", `document.querySelector("#got").textContent`, "hello")
	page.noProblems()

	strict := serveAlpineApp(t, secure.Default().CSP, "standard", "", func() live.Component { return &standardView{} }, alpine.Standard())
	page.call("Page.navigate", map[string]any{"url": strict.URL + "/page"})
	page.waitFor("standard build under strict CSP reports unsafe-eval", `String(problems.some((p) => p.startsWith("csp script-src") && p.endsWith(" eval")))`, "true")
	if got := page.eval(`document.querySelector("#state").textContent`); got != "" {
		t.Fatalf("standard Alpine evaluated under a CSP without 'unsafe-eval': %q", got)
	}
}
