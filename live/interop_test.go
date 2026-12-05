package live_test

import (
	"context"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
)

var cartTpl = tpl([]string{`<p id="n"><!--f0-->`, `<!--/f0--></p><div id="widget" data-f-ignore data-f-hook="Pay"></div>`},
	[]slot.SlotKind{slot.Text}, []string{""})

type cartView struct {
	N             int
	pushOnMount   bool
	redirectMount string
}

func (v *cartView) Mount(c *live.Ctx) error {
	if v.pushOnMount {
		_ = c.PushEvent("chart:init", map[string]int{"n": 1})
	}
	if v.redirectMount != "" {
		return c.Redirect(v.redirectMount)
	}
	return nil
}

func (v *cartView) Head() template.HTML {
	return template.HTML("<title>Cart " + strconv.Itoa(v.N) + "</title>")
}

func (v *cartView) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	switch name {
	case "accept.token":
		var p struct{ Token string }
		if err := json.Unmarshal(payload, &p); err != nil || p.Token == "" {
			return err
		}
		v.N++
		return c.PushEvent("paid", map[string]bool{"ok": true})
	case "checkout.done":
		return c.Redirect("/thanks")
	}
	return nil
}

func (v *cartView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: cartTpl, Dynamic: map[int]any{0: strconv.Itoa(v.N)}}
}

func cartServer(t *testing.T, view func() *cartView, opts ...live.Option) (*harness, *live.Handler) {
	t.Helper()
	h := &harness{t: t}
	lh := live.New(func() live.Component { return view() }, opts...)
	mux := http.NewServeMux()
	mux.Handle("/page", lh)
	mux.Handle(client.Path(), client.Handler())
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h, lh
}

func frameOf(t *testing.T, raw string) map[string]json.RawMessage {
	t.Helper()
	var f map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		t.Fatalf("frame %s: %v", raw, err)
	}
	return f
}

func TestDeadRenderHeadNonceEndpoint(t *testing.T) {
	h, _ := cartServer(t, func() *cartView { return &cartView{N: 3} },
		live.WithNonce(func(*http.Request) string { return `n"1` }), live.WithEndpoint("/_live/cart"))
	body, _, _ := h.deadRender()
	for _, want := range []string{
		`<head><meta charset="utf-8"><title>Cart 3</title></head>`,
		`data-f-endpoint="/_live/cart"`,
		`<script type="module" src="` + client.Path() + `" nonce="n&#34;1"></script>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dead render lacks %s:\n%s", want, body)
		}
	}
	emb := string(live.EmbedHTML("/_live/cart", "abc"))
	if emb != `<div data-f-live data-f-endpoint="/_live/cart"></div><script type="module" src="`+client.Path()+`" nonce="abc"></script>` {
		t.Fatalf("EmbedHTML = %s", emb)
	}
}

func TestPushEventsAndRedirect(t *testing.T) {
	h, _ := cartServer(t, func() *cartView { return &cartView{pushOnMount: true} })
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	f := frameOf(t, h.recv(c))
	if string(f["t"]) != `"mount"` || string(f["e"]) != `[["chart:init",{"n":1}]]` {
		t.Fatalf("mount frame lacks the Mount's pushed event: %v", f)
	}

	h.send(c, map[string]any{"t": "push", "ref": 1, "n": "accept.token", "p": map[string]string{"token": "tok_1"}})
	f = frameOf(t, h.recv(c))
	if string(f["t"]) != `"diff"` || string(f["ref"]) != "1" || string(f["e"]) != `[["paid",{"ok":true}]]` || !strings.Contains(string(f["d"]), `"0":"1"`) {
		t.Fatalf("push reply = %v", f)
	}

	h.send(c, map[string]any{"t": "push", "ref": 2, "n": "checkout.done"})
	if f = frameOf(t, h.recv(c)); string(f["t"]) != `"diff"` || f["e"] != nil {
		t.Fatalf("diff before redirect = %v", f)
	}
	h.expect(c, `{"t":"redirect","to":"/thanks"}`)
}

func TestPushWithoutEventHandler(t *testing.T) {
	h := newHarness(t)
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.recv(c)
	h.send(c, map[string]any{"t": "push", "ref": 7, "n": "anything"})
	if f := frameOf(t, h.recv(c)); string(f["t"]) != `"err"` || !strings.Contains(string(f["d"]), "W6004") {
		t.Fatalf("push to a view without HandleEvent = %v", f)
	}
}

func TestDeadRenderRedirect(t *testing.T) {
	h, lh := cartServer(t, func() *cartView { return &cartView{redirectMount: "/login?next=%2Fcart"} })
	cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := cl.Get(h.srv.URL + "/page")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/login?next=%2Fcart" {
		t.Fatalf("dead render = %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if st := lh.Stats(); st.Active != 0 {
		t.Fatalf("a redirected dead render left a session: %+v", st)
	}
	for _, bad := range []string{"javascript:alert(1)", "data:text/html,x", "", "/a\r\nb"} {
		if err := (&live.Ctx{}).Redirect(bad); err == nil || !strings.Contains(err.Error(), "relative or http(s)") {
			t.Errorf("Redirect(%q) = %v, want the URL refused", bad, err)
		}
	}
}

func TestEmbeddedRootJoinsWithoutSid(t *testing.T) {
	h, _ := cartServer(t, func() *cartView { return &cartView{N: 2} })
	c := h.join(map[string]any{"url": "/shop"})
	f := frameOf(t, h.recv(c))
	if string(f["t"]) != `"mount"` || string(f["rec"]) != `"remount"` || f["sid"] == nil || !strings.Contains(string(f["d"]), `"0":"2"`) {
		t.Fatalf("embedded join = %v", f)
	}
}

func readClose(t *testing.T, c *websocket.Conn) (frames []string, code websocket.StatusCode) {
	t.Helper()
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, b, err := c.Read(ctx)
		cancel()
		if err != nil {
			return frames, websocket.CloseStatus(err)
		}
		frames = append(frames, string(b))
	}
}

func TestShutdownClosesWithGoingAway(t *testing.T) {
	h, lh := cartServer(t, func() *cartView { return &cartView{} })
	var conns []*websocket.Conn
	for range 3 {
		_, sid, fp := h.deadRender()
		c := h.join(map[string]any{"sid": sid, "fp": fp})
		h.recv(c)
		conns = append(conns, c)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := lh.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	for i, c := range conns {
		if _, code := readClose(t, c); code != websocket.StatusGoingAway {
			t.Fatalf("socket %d closed with %v, want 1001", i, code)
		}
	}
	if st := lh.Stats(); st.Active != 0 || st.Detached != 0 {
		t.Fatalf("sessions after Shutdown: %+v", st)
	}
	c := h.join(map[string]any{"url": "/page"})
	if _, code := readClose(t, c); code != websocket.StatusGoingAway {
		t.Fatalf("join after Shutdown closed with %v, want 1001", code)
	}
}

func TestEvictBinding(t *testing.T) {
	h, lh := cartServer(t, func() *cartView { return &cartView{} },
		live.WithSessionBinding(func(r *http.Request) string {
			ck, _ := r.Cookie("sess")
			if ck == nil {
				return ""
			}
			return ck.Value
		}))
	open := func(who string) *websocket.Conn {
		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/page", nil)
		req.AddCookie(&http.Cookie{Name: "sess", Value: who})
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(res.Body)
		res.Body.Close()
		sid, fp := sidRE.FindStringSubmatch(string(b))[1], fpRE.FindStringSubmatch(string(b))[1]
		c, _, err := h.dial(http.Header{"Cookie": {"sess=" + who}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.CloseNow() })
		h.send(c, map[string]any{"t": "join", "sid": sid, "fp": fp})
		h.recv(c)
		return c
	}
	alice1, alice2, bob := open("alice"), open("alice"), open("bob")
	if n := lh.EvictBinding("alice"); n != 2 {
		t.Fatalf("EvictBinding = %d, want 2", n)
	}
	for _, c := range []*websocket.Conn{alice1, alice2} {
		frames, code := readClose(t, c)
		if code != websocket.StatusPolicyViolation || len(frames) != 1 || !strings.Contains(frames[0], live.CodeSessionRevoked) {
			t.Fatalf("evicted socket: frames %v close %v", frames, code)
		}
	}
	if st := lh.Stats(); st.Active != 1 {
		t.Fatalf("stats = %+v, want bob's session left", st)
	}
	h.send(bob, map[string]any{"t": "ping"})
	h.expect(bob, `{"t":"pong"}`)
	if lh.EvictBinding("") != 0 {
		t.Fatal("empty key evicted sessions")
	}
}
