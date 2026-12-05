package live_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
)

type gatePage struct {
	page
	mountErr error
}

func (g *gatePage) Mount(c *live.Ctx) error {
	if g.mountErr != nil {
		return g.mountErr
	}
	return g.page.Mount(c)
}

type httpStatusErr int

func (e httpStatusErr) Error() string   { return "status error" }
func (e httpStatusErr) HTTPStatus() int { return int(e) }

func newGate(t *testing.T, mountErr error, opts ...live.Option) *harness {
	t.Helper()
	h := &harness{t: t}
	mux := http.NewServeMux()
	mux.Handle("/page", live.New(func() live.Component {
		return &gatePage{page: page{mounts: &h.mounts}, mountErr: mountErr}
	}, opts...))
	mux.Handle(client.Path(), client.Handler())
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)
	return h
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureLog(t *testing.T) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

func get(t *testing.T, h *harness, hdr map[string]string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", h.srv.URL+"/page", nil)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(res.Body)
	return res.StatusCode, b.String()
}

func TestMountStatusErrorsAnswerTheirStatus(t *testing.T) {
	logs := captureLog(t)
	for name, c := range map[string]struct {
		err  error
		want int
		body string
	}{
		"not found":     {&live.StatusError{Code: 404}, 404, "Not Found"},
		"gone message":  {&live.StatusError{Code: 410, Message: "link removed"}, 410, "link removed"},
		"forbidden":     {&live.StatusError{Code: 403, Err: errors.New("not yours")}, 403, "Forbidden"},
		"wrapped":       {errors.Join(errors.New("ctx"), &live.StatusError{Code: 404}), 404, "Not Found"},
		"foreign iface": {httpStatusErr(410), 410, "Gone"},
		"bad code":      {httpStatusErr(200), 500, "mount failed"},
		"plain":         {errors.New("boom"), 500, "mount failed"},
	} {
		h := newGate(t, c.err)
		code, body := get(t, h, nil)
		if code != c.want || !strings.Contains(body, c.body) {
			t.Errorf("%s: %d %q, want %d %q", name, code, body, c.want, c.body)
		}
		if strings.Contains(body, "boom") || strings.Contains(body, "not yours") {
			t.Errorf("%s: body leaks the error: %q", name, body)
		}
	}
	if got := (&live.StatusError{Code: 404, Message: "x", Err: errors.New("y")}).HTTPStatus(); got != 404 {
		t.Fatal(got)
	}
	out := logs.String()
	if strings.Count(out, "mount failed") != 2 {
		t.Fatalf("want 2 logged errors (bad code and plain), got:\n%s", out)
	}
}

func TestMountErrorIsLoggedWithViewAndRequestID(t *testing.T) {
	logs := captureLog(t)
	h := newGate(t, errors.New("PathValue(id) is empty"))
	if code, _ := get(t, h, map[string]string{"X-Request-ID": "req-42"}); code != 500 {
		t.Fatal(code)
	}
	out := logs.String()
	for _, want := range []string{"level=ERROR", "view=live_test.gatePage", "request_id=req-42", "PathValue(id) is empty", "path=/page"} {
		if !strings.Contains(out, want) {
			t.Errorf("log lacks %q:\n%s", want, out)
		}
	}

	logs2 := captureLog(t)
	h = newGate(t, errors.New("x"), live.WithRequestID(func(*http.Request) string { return "custom-id" }))
	get(t, h, nil)
	if !strings.Contains(logs2.String(), "request_id=custom-id") {
		t.Fatalf("WithRequestID ignored:\n%s", logs2.String())
	}
}

func TestDevErrorsExposeMountError(t *testing.T) {
	captureLog(t)
	h := newGate(t, errors.New("PathValue(id) is empty"), live.WithDevErrors(true))
	req, _ := http.NewRequest("GET", h.srv.URL+"/page", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(res.Body)
	if res.StatusCode != 500 || res.Header.Get(live.DevErrorHeader) == "" || !strings.Contains(b.String(), "PathValue(id) is empty") {
		t.Fatalf("%d %v %q", res.StatusCode, res.Header, b.String())
	}
}

func TestWebSocketJoinMountStatusError(t *testing.T) {
	captureLog(t)
	h := newGate(t, &live.StatusError{Code: 404})
	c := h.join(map[string]any{"sid": "gone", "fp": "x"})
	var f struct {
		T string
		D struct{ Code, Msg string }
	}
	if err := json.Unmarshal([]byte(h.recv(c)), &f); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if f.T != "err" || f.D.Code != "W0404" || f.D.Msg != "Not Found" {
		t.Fatalf("frame = %+v", f)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, _, err := c.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("close = %v", err)
	}
}

func TestSSEJoinMountStatusError(t *testing.T) {
	logs := captureLog(t)
	h := newGate(t, &live.StatusError{Code: 410})
	b, _ := json.Marshal(map[string]any{"t": "join", "sid": "gone", "fp": "x"})
	req, _ := http.NewRequest("POST", h.srv.URL+"/page", bytes.NewReader(b))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	line, _ := bufio.NewReader(res.Body).ReadString('\n')
	if res.StatusCode != 410 || !strings.Contains(line, `"code":"W0410"`) {
		t.Fatalf("%d %q", res.StatusCode, line)
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("a 410 was logged as an error:\n%s", logs.String())
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type frame struct {
	T   string
	Ref int
	D   map[string]any
}

func (h *harness) frame(c *websocket.Conn) frame {
	h.t.Helper()
	var f frame
	if err := json.Unmarshal([]byte(h.recv(c)), &f); err != nil {
		h.t.Fatal(err)
	}
	return f
}

func (h *harness) evt(c *websocket.Conn, ref int, handler string) frame {
	h.t.Helper()
	h.send(c, map[string]any{"t": "evt", "ref": ref, "h": handler})
	return h.frame(c)
}

func joined(t *testing.T, h *harness) *websocket.Conn {
	t.Helper()
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	if f := h.frame(c); f.T != "mount" {
		t.Fatalf("join: %+v", f)
	}
	return c
}

func TestEventLimitRefusesWithoutEndingTheSession(t *testing.T) {
	clk := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	h := newGate(t, nil, live.WithSecret([]byte("k")), live.WithEventLimit(2, time.Second), live.WithClock(clk.Now))
	c := joined(t, h)

	if f := h.evt(c, 1, "h0"); f.T != "diff" || f.D["0"] != "1" {
		t.Fatalf("first: %+v", f)
	}
	if f := h.evt(c, 2, "h0"); f.T != "diff" || f.D["0"] != "2" {
		t.Fatalf("second: %+v", f)
	}
	f := h.evt(c, 3, "h0")
	if f.T != "err" || f.Ref != 3 || f.D["code"] != "W0429" || f.D["retry_ms"] != "501" {
		t.Fatalf("third: %+v", f)
	}
	if f := h.evt(c, 4, "h0"); f.T != "err" || f.D["code"] != "W0429" {
		t.Fatalf("still limited: %+v", f)
	}

	clk.Advance(500 * time.Millisecond)
	if f := h.evt(c, 5, "h0"); f.T != "diff" || f.D["0"] != "3" {
		t.Fatalf("after refill (the refused events did not run): %+v", f)
	}
	h.send(c, map[string]any{"t": "ping"})
	if f := h.frame(c); f.T != "pong" {
		t.Fatalf("session did not survive: %+v", f)
	}
}

func TestEventLimitIsPerSession(t *testing.T) {
	clk := &fakeClock{t: time.Unix(0, 0)}
	h := newGate(t, nil, live.WithSecret([]byte("k")), live.WithEventLimit(1, time.Hour), live.WithClock(clk.Now))
	a, b := joined(t, h), joined(t, h)
	if f := h.evt(a, 1, "h0"); f.T != "diff" {
		t.Fatalf("a: %+v", f)
	}
	if f := h.evt(a, 2, "h0"); f.D["code"] != "W0429" {
		t.Fatalf("a not limited: %+v", f)
	}
	if f := h.evt(b, 1, "h0"); f.T != "diff" {
		t.Fatalf("b shares a's budget: %+v", f)
	}
}

func TestEventAuthorizer(t *testing.T) {
	var seen atomic.Pointer[live.Event]
	var view atomic.Value
	h := newGate(t, nil, live.WithSecret([]byte("k")), live.WithEventAuthorizer(func(ctx context.Context, s *live.Session, ev live.Event) error {
		seen.Store(&ev)
		view.Store(s.View() + "|" + s.Request().URL.Path)
		if _, ok := ctx.(*live.Ctx); !ok {
			return errors.New("ctx is not a *live.Ctx")
		}
		switch ev.Handler {
		case "h1":
			return &live.EventRejection{Code: "W0451", Message: "read only"}
		case "h2":
			return errors.New("database password is hunter2")
		case "h3":
			return &live.EventRejection{Code: "nope"}
		case "h4":
			panic("hook bug")
		}
		return nil
	}))
	c := joined(t, h)

	if f := h.evt(c, 1, "h0"); f.T != "diff" || f.D["0"] != "1" {
		t.Fatalf("allowed: %+v", f)
	}
	if ev := seen.Load(); ev.Handler != "h0" || ev.Ref != 1 {
		t.Fatalf("event = %+v", ev)
	}
	if v := view.Load(); v != "live_test.gatePage|/page" {
		t.Fatalf("session = %v", v)
	}
	if f := h.evt(c, 2, "h1"); f.T != "err" || f.Ref != 2 || f.D["code"] != "W0451" || f.D["msg"] != "read only" {
		t.Fatalf("rejection: %+v", f)
	}
	if f := h.evt(c, 3, "h2"); f.D["code"] != "W0403" || strings.Contains(fmt.Sprint(f.D["msg"]), "hunter2") {
		t.Fatalf("plain error: %+v", f)
	}
	if f := h.evt(c, 4, "h3"); f.D["code"] != "W0403" || f.D["msg"] != "event rejected" {
		t.Fatalf("bad code: %+v", f)
	}
	if f := h.evt(c, 5, "h4"); f.T != "err" || f.D["code"] != "W0403" {
		t.Fatalf("panic: %+v", f)
	}
	if f := h.evt(c, 6, "h0"); f.T != "diff" || f.D["0"] != "2" {
		t.Fatalf("session did not survive: %+v", f)
	}
}
