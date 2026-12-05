package live_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/live"
)

type sseEvent struct{ id, data string }

type sseStream struct {
	t      *testing.T
	events chan sseEvent
	cancel context.CancelFunc
	c      string
}

// openSSE POSTs join to /page as an SSE client, and reads the stream's
// events.
func (h *harness) openSSE(join map[string]any, hdr http.Header) *sseStream {
	h.t.Helper()
	join["t"] = "join"
	b, _ := json.Marshal(join)
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+"/page?x=1&y=2", bytes.NewReader(b))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		cancel()
		h.t.Fatal(err)
	}
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		cancel()
		h.t.Fatalf("sse: %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	s := &sseStream{t: h.t, events: make(chan sseEvent, 64), cancel: cancel}
	h.t.Cleanup(cancel)
	go func() {
		defer res.Body.Close()
		defer close(s.events)
		r := bufio.NewReader(res.Body)
		var ev sseEvent
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSuffix(line, "\n")
			switch {
			case line == "":
				if ev.data != "" {
					s.events <- ev
				}
				ev = sseEvent{}
			case strings.HasPrefix(line, "id: "):
				ev.id = line[4:]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[6:]
			}
		}
	}()
	return s
}

func (s *sseStream) next() sseEvent {
	s.t.Helper()
	select {
	case ev, ok := <-s.events:
		if !ok {
			s.t.Fatal("stream ended")
		}
		return ev
	case <-time.After(5 * time.Second):
		s.t.Fatal("timed out waiting for an SSE event")
	}
	return sseEvent{}
}

func (s *sseStream) open() *sseStream {
	s.t.Helper()
	var f struct{ T, C string }
	if ev := s.next(); json.Unmarshal([]byte(ev.data), &f) != nil || f.T != "open" || f.C == "" {
		s.t.Fatalf("first event %+v, want open", ev)
	}
	s.c = f.C
	return s
}

func (s *sseStream) expect(id, data string) string {
	s.t.Helper()
	ev := s.next()
	if ev.id != id || ev.data != data {
		s.t.Fatalf("event\n got: id=%q %s\nwant: id=%q %s", ev.id, ev.data, id, data)
	}
	return ev.data
}

func (h *harness) postEvt(c string, m map[string]any, hdr http.Header) (int, string) {
	h.t.Helper()
	m["t"], m["c"] = "evt", c
	b, _ := json.Marshal(m)
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/page", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(body)
}

// newPageHarness is newHarness that also returns the Live handler.
func newPageHarness(t *testing.T, opts ...live.Option) (*harness, *live.Handler) {
	t.Helper()

	h := &harness{t: t}
	lh := live.New(func() live.Component { return &page{mounts: &h.mounts} }, opts...)
	mux := http.NewServeMux()
	mux.Handle("/page", lh)
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h, lh
}

// newBoardPage is newBoardHarness that also returns the Live handler.
func newBoardPage(t *testing.T, opts ...live.Option) (*boardHarness, *live.Handler) {
	t.Helper()

	bh := &boardHarness{harness: &harness{t: t}, topic: &topic{}}
	lh := live.New(func() live.Component { return &board{topic: bh.topic, mounts: &bh.mounts} }, opts...)
	mux := http.NewServeMux()
	mux.Handle("/page", lh)
	bh.srv = httptest.NewServer(mux)
	t.Cleanup(bh.srv.Close)
	return bh, lh
}

func TestSSEPostEndToEnd(t *testing.T) {
	h, lh := newPageHarness(t, live.WithSecret([]byte("k")), live.WithGrace(time.Minute))
	_, sid, fp := h.deadRender()

	s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, nil).open()
	s.expect("1", `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
	if n := h.mounts.Load(); n != 1 {
		t.Fatalf("Mount ran %d times, want once", n)
	}

	if code, _ := h.postEvt(s.c, map[string]any{"ref": 1, "h": "1.k2.h0"}, nil); code != http.StatusAccepted {
		t.Fatalf("post = %d", code)
	}
	s.expect("2", `{"d":{"1":{"k":{"1":{"0":"done"}},"kc":3}},"ref":1,"seq":2,"t":"diff"}`)
	h.postEvt(s.c, map[string]any{"ref": 2, "h": "h4"}, nil)
	f3 := s.expect("3", `{"d":{"3":false,"sig":{"0":true}},"ref":2,"seq":3,"t":"diff"}`)
	h.postEvt(s.c, map[string]any{"ref": 3, "h": "nope"}, nil)
	s.expect("", `{"d":{"code":"W6004","msg":"unknown handler nope"},"ref":3,"t":"err"}`)

	if code, body := h.postEvt("no-such-stream", map[string]any{"ref": 4, "h": "h0"}, nil); code != http.StatusGone || !strings.Contains(body, "W6011") {
		t.Fatalf("post to an unknown stream = %d %s", code, body)
	}

	// The stream drops after the client applied seq 2. A reconnecting
	// EventSource sends Last-Event-ID; seq 3 replays from the ring.
	old := s.c
	s.cancel()
	eventually(t, "the stream to detach", func() bool { return lh.Stats().Detached == 1 })
	if code, _ := h.postEvt(old, map[string]any{"ref": 5, "h": "h0"}, nil); code != http.StatusGone {
		t.Fatalf("post to a closed stream = %d", code)
	}
	s = h.openSSE(map[string]any{"sid": sid, "fp": fp}, http.Header{"Last-Event-ID": {"2"}}).open()
	s.expect("3", `{"frames":[`+f3+`],"rec":"replay","seq":3,"t":"resume"}`)
	h.postEvt(s.c, map[string]any{"ref": 6, "h": "h0"}, nil)
	s.expect("4", `{"d":{"0":"1","2":{"t":"`+posTpl.Fingerprint+`"},"p":{"`+posTpl.Fingerprint+`":`+templateJSON(posTpl)+`}},"ref":6,"seq":4,"t":"diff"}`)

	// The runtime's own reconnect carries "last" in the join instead.
	s.cancel()
	s = h.openSSE(map[string]any{"sid": sid, "fp": fp, "last": 4}, nil).open()
	s.expect("4", `{"frames":[],"rec":"replay","seq":4,"t":"resume"}`)

	// A WebSocket join replaces the SSE stream, and the stream ends.
	c := h.join(map[string]any{"sid": sid, "fp": fp, "last": 4})
	h.expect(c, `{"frames":[],"rec":"replay","seq":4,"t":"resume"}`)
	select {
	case _, ok := <-s.events:
		if ok {
			t.Fatal("replaced stream got another event")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replaced stream did not end")
	}
	if n := h.mounts.Load(); n != 1 {
		t.Fatalf("Mount ran %d times, want once", n)
	}
}

func TestSSERemountRecoversAfterEviction(t *testing.T) {
	h, lh := newBoardPage(t, live.WithSecret([]byte("k")), live.WithMaxDetached(1))

	_, sid, fp := h.deadRender()
	s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, nil).open()
	s.expect("1", `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
	h.postEvt(s.c, map[string]any{"ref": 1, "h": "h0", "form": map[string]any{"title": "Ship"}}, nil)
	s.expect("2", `{"d":{"0":"Ship"},"ref":1,"seq":2,"t":"diff"}`)
	s.cancel()
	eventually(t, "the first session to detach", func() bool { return lh.Stats().Detached == 1 })

	// A second detached session evicts the first under WithMaxDetached(1).
	_, sid2, _ := h.deadRender()
	s2 := h.openSSE(map[string]any{"sid": sid2, "fp": fp}, nil).open()
	s2.next()
	s2.cancel()
	eventually(t, "the first session to be evicted", func() bool { return lh.Stats().Evictions == 1 })

	s = h.openSSE(map[string]any{
		"sid": sid, "fp": fp, "last": 2, "url": "/page?x=1",
		"sig":  map[string]any{"0": "draft", "1": true},
		"form": map[string]any{"title": "Ship"},
	}, nil).open()
	var f struct {
		Rec, Sid string
		Seq      int
		D        map[string]json.RawMessage
	}
	if err := json.Unmarshal([]byte(s.next().data), &f); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if f.Rec != "remount" || f.Sid == "" || f.Sid == sid || string(f.D["1"]) != `"Ship@/page?x=1"` || string(f.D["sig"]) != `{"0":"draft","1":true}` {
		t.Fatalf("remount = %+v", f)
	}
	if code, _ := h.postEvt(s.c, map[string]any{"ref": 2, "h": "h0", "form": map[string]any{"title": "Ops"}}, nil); code != http.StatusAccepted {
		t.Fatalf("post after remount = %d", code)
	}
	s.expect("2", `{"d":{"0":"Ops"},"ref":2,"seq":2,"t":"diff"}`)
}

func TestSSESubscriptionWhileDetachedReplays(t *testing.T) {
	h, lh := newBoardPage(t, live.WithSecret([]byte("k")), live.WithGrace(time.Minute))
	_, sid, fp := h.deadRender()
	s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, nil).open()
	s.expect("1", `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
	h.topic.Publish("a")
	s.expect("2", `{"d":{"0":"a"},"seq":2,"t":"diff"}`)
	s.cancel()
	eventually(t, "the stream to detach", func() bool { return lh.Stats().Detached == 1 })
	h.topic.Publish("offline")
	time.Sleep(50 * time.Millisecond)
	s = h.openSSE(map[string]any{"sid": sid, "fp": fp}, http.Header{"Last-Event-ID": {"2"}}).open()
	s.expect("3", `{"frames":[{"d":{"0":"a,offline"},"seq":3,"t":"diff"}],"rec":"replay","seq":3,"t":"resume"}`)
}

func TestSSESessionBinding(t *testing.T) {
	h := newHarness(t, live.WithSecret([]byte("k")), live.WithSessionBinding(func(r *http.Request) string {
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

	bad := h.openSSE(map[string]any{"sid": sid, "fp": fp}, http.Header{"Cookie": {"auth=mallory"}})
	bad.expect("", `{"d":{"code":"W6007","msg":"session belongs to another auth session"},"t":"err"}`)

	alice := http.Header{"Cookie": {"auth=alice"}}
	s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, alice).open()
	s.expect("1", `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
	if code, body := h.postEvt(s.c, map[string]any{"ref": 1, "h": "h0"}, http.Header{"Cookie": {"auth=mallory"}}); code != http.StatusForbidden || !strings.Contains(body, "W6007") {
		t.Fatalf("post as another user = %d %s", code, body)
	}
	if code, _ := h.postEvt(s.c, map[string]any{"ref": 2, "h": "h0"}, alice); code != http.StatusAccepted {
		t.Fatalf("post as alice = %d", code)
	}
	s.expect("2", `{"d":{"0":"1","2":{"t":"`+posTpl.Fingerprint+`"},"p":{"`+posTpl.Fingerprint+`":`+templateJSON(posTpl)+`}},"ref":2,"seq":2,"t":"diff"}`)
	if h.mounts.Load() != 1 {
		t.Fatalf("mounts = %d", h.mounts.Load())
	}
}

func TestSSECrossOriginRejected(t *testing.T) {
	h := newHarness(t)
	_, sid, fp := h.deadRender()
	b, _ := json.Marshal(map[string]any{"t": "join", "sid": sid, "fp": fp})
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+"/page", bytes.NewReader(b))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "http://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin SSE = %d", res.StatusCode)
	}
	s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, nil).open()
	code, _ := h.postEvt(s.c, map[string]any{"ref": 1, "h": "h0"}, http.Header{"Origin": {"http://evil.example"}})
	if code != http.StatusForbidden {
		t.Fatalf("cross-origin POST = %d", code)
	}
}

// TestSSEJoinIsNeverReadFromTheURL: a join in the query string attaches
// nothing, and a join POST must be JSON.
func TestSSEJoinIsNeverReadFromTheURL(t *testing.T) {
	h := newHarness(t, live.WithSecret([]byte("k")))
	_, sid, fp := h.deadRender()
	b, _ := json.Marshal(map[string]any{"t": "join", "sid": sid, "fp": fp})
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/page?f-join="+url.QueryEscape(string(b)), nil)
	req.Header.Set("Accept", "text/event-stream")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if ct := res.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("a GET with f-join opened a stream: %d %q", res.StatusCode, ct)
	}

	before := h.mounts.Load()
	req, _ = http.NewRequest(http.MethodPost, h.srv.URL+"/page", bytes.NewReader(b))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "text/plain")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain join = %d", res.StatusCode)
	}
	if n := h.mounts.Load(); n != before {
		t.Fatalf("a rejected join ran Mount: %d -> %d", before, n)
	}
}

func TestTransportModes(t *testing.T) {
	sseOnly := newHarness(t, live.WithTransport(live.TransportSSE))
	body, sid, fp := sseOnly.deadRender()
	if !strings.Contains(body, `data-f-transport="sse"`) {
		t.Fatalf("SSE-only dead render lacks the transport hint:\n%s", body)
	}
	if _, res, err := sseOnly.dial(nil); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("WebSocket on an SSE-only handler: err=%v res=%v", err, res)
	}
	sseOnly.openSSE(map[string]any{"sid": sid, "fp": fp}, nil).open().expect("1", `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)

	wsOnly := newHarness(t, live.WithTransport(live.TransportWebSocket))
	body, _, _ = wsOnly.deadRender()
	if !strings.Contains(body, `data-f-transport="ws"`) {
		t.Fatalf("WebSocket-only dead render lacks the transport hint:\n%s", body)
	}
	if code, _ := wsOnly.postEvt("x", map[string]any{"h": "h0"}, nil); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST on a WebSocket-only handler = %d", code)
	}

	auto := newHarness(t)
	body, _, _ = auto.deadRender()
	if strings.Contains(body, "data-f-transport") {
		t.Fatalf("an HTTP/1.1 page in auto mode got a transport hint:\n%s", body)
	}
	res, err := http.Post(auto.srv.URL+"/page", "text/plain", strings.NewReader(`{"t":"evt"}`))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain POST = %d", res.StatusCode)
	}
	if _, _, err := auto.dial(nil); err != nil {
		t.Fatalf("WebSocket in auto mode: %v", err)
	}
}

func TestAutoModePrefersSSEOverHTTP2(t *testing.T) {
	h := live.New(func() live.Component { return &page{mounts: new(atomic.Int32)} })
	req := httptest.NewRequest(http.MethodGet, "/page", nil)
	req.ProtoMajor, req.ProtoMinor, req.Proto = 2, 0, "HTTP/2.0"
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `data-f-transport="sse"`) {
		t.Fatalf("an HTTP/2 page in auto mode lacks the SSE hint:\n%s", w.Body.String())
	}
}

func TestDeadRenderCarriesCSRFToken(t *testing.T) {
	for tok, want := range map[string]string{
		`a<b"c`: ` data-f-csrf="a&lt;b&#34;c"`,
		"":      "",
	} {
		h, _ := newPageHarness(t, live.WithCSRFToken(func(*http.Request) string { return tok }))
		res, err := http.Get(h.srv.URL + "/page")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		got := ""
		if i := bytes.Index(body, []byte(" data-f-csrf=")); i >= 0 {
			got = string(body[i : i+bytes.IndexByte(body[i+14:], '"')+15])
		}
		if got != want {
			t.Errorf("token %q: root has %q, want %q", tok, got, want)
		}
	}
}
