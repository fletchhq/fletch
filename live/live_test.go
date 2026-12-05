package live_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
)

// page is written in the shape crest gen emits for a view with a counter,
// a keyed list, an {if} block, and a signal-bound panel.
type page struct {
	Count  int
	Items  []*item
	Open   live.Local[bool]
	next   int
	mounts *atomic.Int32
}

type item struct {
	ID    int
	Title string
	Done  bool
}

func tpl(statics []string, kinds []slot.SlotKind, names []string) slot.Template {
	return slot.Template{Fingerprint: slot.Fingerprint(statics, kinds, names), Statics: statics, Kinds: kinds, Names: names}
}

var (
	rowTpl = tpl(
		[]string{`<li data-fa="0:class 1:data-f-click"`, ``, `><!--f2-->`, `<!--/f2--></li>`},
		[]slot.SlotKind{slot.Attr, slot.Attr, slot.Text}, []string{"class", "data-f-click", ""})
	posTpl  = tpl([]string{`<p>positive</p>`}, []slot.SlotKind{}, []string{})
	rootTpl = tpl([]string{
		`<main><h1><!--f0-->`,
		`<!--/f0--></h1><ul><!--f1-->`,
		`<!--/f1--></ul><!--f2-->`,
		`<!--/f2--><button data-f-click="h0">+</button><button data-f-click-op="[[&#34;g&#34;,0],[&#34;!&#34;],[&#34;s&#34;,0]]">open</button><div data-f-show="[[&#34;g&#34;,0]]" data-fa="3:hidden"`,
		`>panel</div></main>`,
	}, []slot.SlotKind{slot.Text, slot.List, slot.Block, slot.Attr}, []string{"", "", "", "hidden"})
)

func (p *page) Mount(c *live.Ctx) error {
	p.mounts.Add(1)
	if c.Request() == nil {
		return errors.New("no request")
	}
	p.Items = []*item{{ID: 1, Title: "Write ADR"}, {ID: 2, Title: "Ship runtime"}, {ID: 3, Title: "Bench router"}}
	p.next = 4
	return nil
}

func (p *page) Inc(ctx context.Context) error { p.Count++; return nil }
func (p *page) Add(ctx context.Context) error {
	p.Items = append(p.Items, &item{ID: p.next, Title: "Item " + strconv.Itoa(p.next)})
	p.next++
	return nil
}
func (p *page) DropFirst(ctx context.Context) error { p.Items = p.Items[1:]; return nil }
func (p *page) Show(ctx context.Context) error      { p.Open.Set(true); return nil }
func (p *page) Fail(ctx context.Context) error      { return errors.New("database is down") }
func (p *page) Toggle(ctx context.Context, id int) error {
	if _, ok := ctx.(*live.Ctx); !ok {
		return errors.New("action context is not a *live.Ctx")
	}
	for _, it := range p.Items {
		if it.ID == id {
			it.Done = !it.Done
		}
	}
	return nil
}

func (p *page) RenderSlots(t *slot.Track) slot.Rendered {
	h := map[string]slot.Handler{"h0": p.Inc, "h1": p.Add, "h2": p.DropFirst, "h3": p.Fail, "h4": p.Show}
	d := map[int]any{}
	if t.Dirty("Count") {
		d[0] = strconv.Itoa(p.Count)
	}
	l := &slot.Keyed{Template: rowTpl}
	for _, it := range p.Items {
		key := strconv.Itoa(it.ID)
		pre := "1.k" + key + "."
		l.Items = append(l.Items, slot.Item{Key: key, Dynamic: map[int]any{0: map[bool]string{true: "done"}[it.Done], 1: pre + "h0", 2: it.Title}})
		h[pre+"h0"] = func(ctx context.Context) error { return p.Toggle(ctx, it.ID) }
	}
	d[1] = l
	d[2] = nil
	if p.Count > 0 {
		d[2] = &slot.Rendered{Template: posTpl, Dynamic: map[int]any{}}
	}
	d[3] = !p.Open.Get()
	return slot.Rendered{Template: rootTpl, Dynamic: d, Signals: map[int]any{0: p.Open.Get()}, Handlers: h}
}

type harness struct {
	t      *testing.T
	srv    *httptest.Server
	mounts atomic.Int32
}

func newHarness(t *testing.T, opts ...live.Option) *harness {
	t.Helper()

	h := &harness{t: t}
	mux := http.NewServeMux()
	mux.Handle("/page", live.New(func() live.Component { return &page{mounts: &h.mounts} }, opts...))
	mux.Handle(client.Path(), client.Handler())
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

var (
	sidRE = regexp.MustCompile(`data-f-sid="([^"]+)"`)
	fpRE  = regexp.MustCompile(`data-f-fp="([^"]+)"`)
)

func (h *harness) deadRender() (body, sid, fp string) {
	h.t.Helper()
	res, err := http.Get(h.srv.URL + "/page")
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	body = string(b)
	if res.StatusCode != 200 || sidRE.FindStringSubmatch(body) == nil {
		h.t.Fatalf("dead render %d:\n%s", res.StatusCode, body)
	}
	return body, sidRE.FindStringSubmatch(body)[1], fpRE.FindStringSubmatch(body)[1]
}

func (h *harness) dial(header http.Header) (*websocket.Conn, *http.Response, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return websocket.Dial(ctx, "ws"+strings.TrimPrefix(h.srv.URL, "http")+"/page", &websocket.DialOptions{HTTPHeader: header})
}

func (h *harness) join(m map[string]any) *websocket.Conn {
	h.t.Helper()
	c, _, err := h.dial(nil)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = c.CloseNow() })
	m["t"] = "join"
	h.send(c, m)
	return c
}

func (h *harness) send(c *websocket.Conn, v any) {
	h.t.Helper()
	b, _ := json.Marshal(v)
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) recv(c *websocket.Conn) string {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, b, err := c.Read(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

func (h *harness) expect(c *websocket.Conn, want string) string {
	h.t.Helper()
	got := h.recv(c)
	if got != want {
		h.t.Fatalf("frame\n got: %s\nwant: %s", got, want)
	}
	return got
}

func templateJSON(t slot.Template) string {
	b, _ := json.Marshal(map[string]any{"s": t.Statics, "sk": t.Kinds, "sn": t.Names})
	return string(b)
}

func TestEndToEnd(t *testing.T) {
	h := newHarness(t, live.WithSecret([]byte("test secret")), live.WithReplay(3))

	body, sid, fp := h.deadRender()
	if fp != rootTpl.Fingerprint {
		t.Fatalf("fp = %s, want %s", fp, rootTpl.Fingerprint)
	}
	for _, want := range []string{
		`<main><h1><!--f0-->0<!--/f0--></h1><ul><!--f1--><!--fr--><li data-fa="0:class 1:data-f-click" class="" data-f-click="1.k1.h0"><!--f2-->Write ADR<!--/f2--></li><!--/fr-->`,
		`<div data-f-show="[[&#34;g&#34;,0]]" data-fa="3:hidden" hidden>panel</div>`,
		`data-f-sig="{&#34;0&#34;:false}"`,
		`<script type="module" src="` + client.Path() + `"></script>`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("dead render missing %q:\n%s", want, body)
		}
	}

	res, err := http.Get(h.srv.URL + client.Path())
	if err != nil {
		t.Fatal(err)
	}
	js, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") || string(js) != string(client.Source()) {
		t.Fatalf("runtime: %d %q, %d bytes", res.StatusCode, res.Header.Get("Content-Type"), len(js))
	}

	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.expect(c, `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
	if n := h.mounts.Load(); n != 1 {
		t.Fatalf("Mount ran %d times, want once", n)
	}

	// Toggle the middle row: only that row's class changes; rows 0 and 2 are omitted.
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "1.k2.h0"})
	toggle := h.expect(c, `{"d":{"1":{"k":{"1":{"0":"done"}},"kc":3}},"ref":1,"seq":2,"t":"diff"}`)
	if len(toggle) > 128 {
		t.Errorf("toggle diff is %d bytes, over the 128-byte budget", len(toggle))
	}

	h.send(c, map[string]any{"t": "evt", "ref": 2, "h": "h0"})
	h.expect(c, `{"d":{"0":"1","2":{"t":"`+posTpl.Fingerprint+`"},"p":{"`+posTpl.Fingerprint+`":`+templateJSON(posTpl)+`}},"ref":2,"seq":3,"t":"diff"}`)

	// Dropping the first row moves the others; nothing else is resent.
	h.send(c, map[string]any{"t": "evt", "ref": 3, "h": "h2"})
	h.expect(c, `{"d":{"1":{"k":{"0":{"km":1},"1":{"km":2}},"kc":2}},"ref":3,"seq":4,"t":"diff"}`)

	h.send(c, map[string]any{"t": "evt", "ref": 4, "h": "h1"})
	h.expect(c, `{"d":{"1":{"k":{"2":{"0":"","1":"1.k4.h0","2":"Item 4","kn":1}},"kc":3,"kt":"`+rowTpl.Fingerprint+`"},"p":{"`+rowTpl.Fingerprint+`":`+templateJSON(rowTpl)+`}},"ref":4,"seq":5,"t":"diff"}`)

	h.send(c, map[string]any{"t": "evt", "ref": 5, "h": "h4"})
	f6 := h.expect(c, `{"d":{"3":false,"sig":{"0":true}},"ref":5,"seq":6,"t":"diff"}`)

	h.send(c, map[string]any{"t": "evt", "ref": 6, "h": "h3"})
	f7 := h.expect(c, `{"d":{},"err":{"code":"W6005","msg":"action failed"},"ref":6,"seq":7,"t":"diff"}`)

	h.send(c, map[string]any{"t": "evt", "ref": 7, "h": "nope"})
	h.expect(c, `{"d":{"code":"W6004","msg":"unknown handler nope"},"ref":7,"t":"err"}`)

	h.send(c, map[string]any{"t": "ping"})
	h.expect(c, `{"t":"pong"}`)

	// Drop the socket; the client last applied seq 5, so 6 and 7 replay,
	// 7 with its err.
	c.Close(websocket.StatusNormalClosure, "")
	c = h.join(map[string]any{"sid": sid, "fp": fp, "last": 5})
	h.expect(c, `{"frames":[`+f6+`,`+f7+`],"rec":"replay","seq":7,"t":"resume"}`)
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h0"})
	h.expect(c, `{"d":{"0":"2"},"ref":1,"seq":8,"t":"diff"}`)

	// The ring holds three frames (6..8); seq 3 is too old to replay.
	c.Close(websocket.StatusNormalClosure, "")
	c = h.join(map[string]any{"sid": sid, "fp": fp, "last": 3})
	var mount struct {
		T   string
		Seq int
		Rec string
		D   map[string]json.RawMessage
	}
	if err := json.Unmarshal([]byte(h.recv(c)), &mount); err != nil {
		t.Fatal(err)
	}
	if mount.T != "mount" || mount.Rec != "rerender" || mount.Seq != 9 || string(mount.D["fp"]) != `"`+fp+`"` || string(mount.D["0"]) != `"2"` || string(mount.D["sig"]) != `{"0":true}` {
		t.Fatalf("rerender mount = %+v", mount)
	}
	var p map[string]json.RawMessage
	if err := json.Unmarshal(mount.D["p"], &p); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(p) != 3 || string(p[fp]) != templateJSON(rootTpl) {
		t.Fatalf("rerender templates = %v", p)
	}
	if h.mounts.Load() != 1 {
		t.Fatal("a rerender must not run Mount again")
	}

	// A forged sid is a new session: Mount runs and the reply is a full remount.
	c2 := h.join(map[string]any{"sid": strings.Split(sid, ".")[0] + ".forged", "fp": fp})
	if err := json.Unmarshal([]byte(h.recv(c2)), &mount); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if mount.Rec != "remount" || string(mount.D["0"]) != `"0"` || h.mounts.Load() != 2 {
		t.Fatalf("remount = %+v, mounts = %d", mount, h.mounts.Load())
	}
}

func TestCrossOriginRejected(t *testing.T) {
	h := newHarness(t)
	_, sid, fp := h.deadRender()
	_, res, err := h.dial(http.Header{"Origin": {"http://evil.example"}})
	if err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin upgrade: err=%v res=%v", err, res)
	}
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.expect(c, `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
}

func TestExpiredSessionsRemount(t *testing.T) {
	h := newHarness(t, live.WithPendingTTL(50*time.Millisecond), live.WithGrace(50*time.Millisecond))

	_, sid, fp := h.deadRender()
	time.Sleep(200 * time.Millisecond)
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	if f := h.recv(c); !strings.Contains(f, `"rec":"remount"`) {
		t.Fatalf("join after pending TTL: %s", f)
	}

	_, sid, fp = h.deadRender()
	c = h.join(map[string]any{"sid": sid, "fp": fp})
	h.expect(c, `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
	c.Close(websocket.StatusNormalClosure, "")
	time.Sleep(200 * time.Millisecond)
	c = h.join(map[string]any{"sid": sid, "fp": fp, "last": 1})
	if f := h.recv(c); !strings.Contains(f, `"rec":"remount"`) {
		t.Fatalf("join after grace: %s", f)
	}
	if n := h.mounts.Load(); n != 4 {
		t.Fatalf("mounts = %d, want 4", n)
	}
}

func TestSessionBinding(t *testing.T) {
	h := newHarness(t, live.WithSecret([]byte("test secret")), live.WithSessionBinding(func(r *http.Request) string {
		c, err := r.Cookie("auth")
		if err != nil {
			return ""
		}
		return c.Value
	}))
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/page", nil)
	req.AddCookie(&http.Cookie{Name: "auth", Value: "alice"})
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	sid, fp := sidRE.FindStringSubmatch(string(b))[1], fpRE.FindStringSubmatch(string(b))[1]

	joinAs := func(cookie string) *websocket.Conn {
		hdr := http.Header{}
		if cookie != "" {
			hdr.Set("Cookie", "auth="+cookie)
		}
		c, _, err := h.dial(hdr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		h.send(c, map[string]any{"t": "join", "sid": sid, "fp": fp})
		return c
	}
	for _, cookie := range []string{"mallory", ""} {
		c := joinAs(cookie)
		h.expect(c, `{"d":{"code":"W6007","msg":"session belongs to another auth session"},"t":"err"}`)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _, err := c.Read(ctx)
		cancel()
		if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("auth %q: close = %v, want policy violation", cookie, err)
		}
	}
	if n := h.mounts.Load(); n != 1 {
		t.Fatalf("a rejected join must not mount; mounts = %d", n)
	}
	c := joinAs("alice")
	h.expect(c, `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
}
