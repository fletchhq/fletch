package shop_test

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/admin/admintest"
	"github.com/fletchhq/fletch/examples/admin/shop"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/nock/sqlite"
	"github.com/fletchhq/fletch/router/secure"
)

// TestStrictCSPInBrowser loads every Phase 1 view in headless Chrome under
// admin.StrictCSP, in light and dark mode, and fails on any CSP violation,
// console error, or page error. Set ADMIN_SCREENS to a directory to keep a
// screenshot of each view.
func TestStrictCSPInBrowser(t *testing.T) {
	db := sqlite.Memory(t)
	ctx := context.Background()
	if err := shop.Migrate(ctx, db.StdDB(), nock.SQLite); err != nil {
		t.Fatal(err)
	}
	if err := shop.Seed(ctx, db); err != nil {
		t.Fatal(err)
	}
	panel, err := shop.NewPanel(db.StdDB(), nock.SQLite, admin.WithSubject(admintest.Subjects(subjects)))
	if err != nil {
		t.Fatal(err)
	}
	csrf, err := fletch.CSRF([]byte(csrfSecret))
	if err != nil {
		t.Fatal(err)
	}
	app := fletch.New(fletch.WithNock(db), fletch.WithAuth(admintest.Auth()))
	app.Use(secure.New(admin.StrictCSP()), csrf)
	if err := fletch.MountAdmin(app, panel); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)

	res, err := http.Get(srv.URL + "/admin/products")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	csp := res.Header.Get("Content-Security-Policy")
	for _, bad := range []string{"unsafe-eval", "unsafe-inline"} {
		if strings.Contains(csp, bad) {
			t.Fatalf("CSP allows %s: %s", bad, csp)
		}
	}

	p := launchChrome(t)
	p.recordProblems()
	p.call("Network.enable", nil)
	p.call("Network.setExtraHTTPHeaders", map[string]any{"headers": map[string]string{admintest.UserHeader: "olive"}})
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false})

	dir := os.Getenv("ADMIN_SCREENS")
	views := []struct{ name, path string }{
		{"dashboard", "/admin"},
		{"index", "/admin/products"},
		{"orders", "/admin/orders?sort=-total"},
		{"detail", "/admin/products/3"},
		{"order-detail", "/admin/orders/ord_102"},
		{"form", "/admin/products/1/edit"},
		{"create", "/admin/products/new"},
	}
	for _, mode := range []struct{ scheme, canvas string }{{"light", "rgb(250, 250, 250)"}, {"dark", "rgb(9, 9, 11)"}} {
		p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": mode.scheme}}})
		for _, v := range views {
			t.Run(mode.scheme+"/"+v.name, func(t *testing.T) {
				p.t = t
				p.navigate(srv.URL + v.path)
				p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
				p.waitFor("canvas color", `getComputedStyle(document.body).backgroundColor`, mode.canvas)
				if strings.Contains(serverHTML(t, srv.URL+v.path), "style=") {
					t.Errorf("%s renders a style attribute", v.path)
				}
				if v.name == "index" {
					p.eval(`(() => { const i = document.querySelector('input[name="q"]'); i.value = "torque"; i.dispatchEvent(new Event("input", {bubbles: true})); return "" })()`)
					p.waitFor("Live search", `String(location.search.includes("q=torque") && !document.body.innerText.includes("Hex nut"))`, "true")
				}
				if v.name == "form" {
					p.eval(`(() => { const w = document.querySelector('.md-edit[data-field="description"]'); w.querySelector("textarea").value = "Hello *` + mode.scheme + `*"; [...w.querySelectorAll("button")].find((b) => b.textContent.trim() === "Preview").click(); return "" })()`)
					p.waitFor("Markdown preview", `document.querySelector('.md-edit[data-field="description"] .md-preview').innerHTML`, "<p>Hello *"+mode.scheme+"*</p>")
					p.eval(`(() => { const i = document.querySelector('input[name="name"]'); i.value = "Anchor bolt ` + mode.scheme + `"; i.dispatchEvent(new Event("input", {bubbles: true})); return "" })()`)
					p.waitFor("dirty counter", `document.querySelector(".dirty-note").innerText.trim()`, "2 unsaved changes")
					if dir != "" {
						p.screenshot(filepath.Join(dir, fmt.Sprintf("form-%s.png", mode.scheme)))
					}
					p.noProblems()
					p.eval(`(() => { document.querySelector('.form-bar button[type="submit"]').click(); return "" })()`)
					p.waitFor("saved", `location.pathname`, "/admin/products/1")
					p.waitFor("saved name", `String(document.body.innerText.includes("Anchor bolt `+mode.scheme+`"))`, "true")
					p.noProblems()
					return
				}
				if dir != "" {
					p.screenshot(filepath.Join(dir, fmt.Sprintf("%s-%s.png", v.name, mode.scheme)))
				}
				p.noProblems()
			})
		}
	}

	t.Run("local fonts", func(t *testing.T) {
		p.t = t
		p.navigate(srv.URL + "/admin/products")
		p.waitFor("fonts", `[...document.fonts].filter((f) => f.status === "loaded").map((f) => f.family.replace(/"/g, "")).sort().join(",")`, "Inter,JetBrains Mono")
		p.noProblems()
	})

	p.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-color-scheme", "value": "light"}}})
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": false})
	for _, v := range []struct{ name, path string }{{"index", "/admin/products"}, {"orders", "/admin/orders"}} {
		t.Run("phone/"+v.name, func(t *testing.T) {
			p.t = t
			p.navigate(srv.URL + v.path)
			p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
			p.waitFor("no page overflow", `String(document.documentElement.scrollWidth <= window.innerWidth && document.body.scrollWidth <= window.innerWidth)`, "true")
			p.waitFor("table scrolls in its wrapper", `(() => { const s = document.querySelector(".table-scroll"); return String(s.scrollWidth > s.clientWidth && getComputedStyle(s).overflowX === "auto") })()`, "true")
			if dir != "" {
				p.screenshot(filepath.Join(dir, fmt.Sprintf("phone-%s.png", v.name)))
			}
			p.noProblems()
		})
	}
	p.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false})

	t.Run("textarea round trip", func(t *testing.T) {
		p.t = t
		col := func(name string) string {
			t.Helper()
			var v sql.NullString
			if err := db.StdDB().QueryRow(`SELECT ` + name + ` FROM products WHERE id = 2`).Scan(&v); err != nil {
				t.Fatal(err)
			}
			return v.String
		}
		areas := `JSON.stringify(["description", "notes", "specs"].map((n) => document.querySelector('textarea[name="' + n + '"]').value))`
		save := func(stock string) {
			t.Helper()
			p.eval(`(() => { const i = document.querySelector('input[name="stock"]'); i.value = "` + stock + `"; i.dispatchEvent(new Event("input", {bubbles: true})); document.querySelector('.form-bar button[type="submit"]').click(); return "" })()`)
			p.waitFor("saved", `location.pathname`, "/admin/products/2")
		}

		p.navigate(srv.URL + "/admin/products/2/edit")
		p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
		p.waitFor("blank textareas", areas, `["","",""]`)
		save("9001")
		for _, c := range []string{"description", "notes", "specs"} {
			if got := col(c); got != "" {
				t.Fatalf("saving stock wrote %s = %q", c, got)
			}
		}

		p.navigate(srv.URL + "/admin/products/2/edit")
		p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
		p.eval(`(() => {
			const set = (n, v) => { const el = document.querySelector('textarea[name="' + n + '"]'); el.value = v; el.dispatchEvent(new Event("input", {bubbles: true})); };
			set("description", "First *line*\n\nSecond");
			set("notes", "Call the <vendor> & check");
			set("specs", '{"thread": "M6"}');
			return "";
		})()`)
		save("9002")
		want := map[string]string{"description": "First *line*\n\nSecond", "notes": "Call the <vendor> & check"}
		for c, w := range want {
			if got := col(c); got != w {
				t.Fatalf("%s saved as %q, want %q", c, got, w)
			}
		}
		specs := col("specs")
		if !strings.Contains(specs, `"thread"`) || strings.Contains(specs, "<!--") {
			t.Fatalf("specs saved as %q", specs)
		}

		p.navigate(srv.URL + "/admin/products/2/edit")
		p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
		if got := p.eval(areas); strings.Contains(got, "<!--") || !strings.Contains(got, `First *line*\n\nSecond`) || !strings.Contains(got, `Call the <vendor> & check`) {
			t.Fatalf("textareas reopened as %s", got)
		}
		save("9003")
		for c, w := range want {
			if got := col(c); got != w {
				t.Fatalf("saving stock changed %s to %q", c, got)
			}
		}
		if got := col("specs"); got != specs {
			t.Fatalf("saving stock changed specs from %q to %q", specs, got)
		}

		lead := map[string]string{"description": "\nLeading *md*", "notes": "\nLeading newline", "specs": "\n{\"thread\": \"M6\"}"}
		for c, v := range lead {
			if _, err := db.StdDB().Exec(`UPDATE products SET `+c+` = ? WHERE id = 2`, v); err != nil {
				t.Fatal(err)
			}
		}
		p.navigate(srv.URL + "/admin/products/2/edit")
		p.waitFor("Alpine started", `String(!!(window.Alpine && document.querySelector("[data-admin-panel]")))`, "true")
		if got, want := p.eval(`JSON.stringify(["description", "notes"].map((n) => document.querySelector('textarea[name="' + n + '"]').value))`), `["\nLeading *md*","\nLeading newline"]`; got != want {
			t.Fatalf("textareas opened as %s, want %s", got, want)
		}
		save("9004")
		for c, w := range lead {
			if got := col(c); got != w {
				t.Fatalf("saving stock changed %s from %q to %q", c, w, got)
			}
		}
		p.noProblems()
	})
}

func serverHTML(t *testing.T, url string) string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set(admintest.UserHeader, "olive")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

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
	c.SetReadLimit(64 << 20)
	t.Cleanup(func() { _ = c.CloseNow() })
	return &cdp{t: t, c: c}
}

func (p *cdp) call(method string, params map[string]any) json.RawMessage {
	p.t.Helper()
	p.next++
	id := p.next
	b, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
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

func (p *cdp) navigate(url string) {
	p.t.Helper()
	p.call("Page.navigate", map[string]any{"url": url})
	p.waitFor("load "+url, `document.readyState`, "complete")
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

func (p *cdp) screenshot(path string) {
	p.t.Helper()
	var r struct{ Data string }
	_ = json.Unmarshal(p.call("Page.captureScreenshot", map[string]any{"format": "png"}), &r)
	b, err := base64.StdEncoding.DecodeString(r.Data)
	if err != nil {
		p.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		p.t.Fatal(err)
	}
}

// recordProblems makes every page record CSP violations, console errors and
// warnings, and uncaught errors in window.problems.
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
