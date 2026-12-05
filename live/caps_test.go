package live

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
)

type capView struct{}

var capTpl = slot.Template{Fingerprint: slot.Fingerprint([]string{"<p>x</p>"}, nil, nil), Statics: []string{"<p>x</p>"}}

func (capView) Mount(*Ctx) error                      { return nil }
func (capView) RenderSlots(*slot.Track) slot.Rendered { return slot.Rendered{Template: capTpl} }

func (h *Handler) counts() (sessions, detached int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.sessions), h.detached.Len()
}

var capSidRE = regexp.MustCompile(`data-f-sid="([^"]*)"`)

type capHarness struct {
	t   *testing.T
	h   *Handler
	srv *httptest.Server
}

func newCapHarness(t *testing.T, opts ...Option) *capHarness {
	t.Helper()

	h := New(func() Component { return capView{} }, append([]Option{WithSecret([]byte("k"))}, opts...)...)
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return &capHarness{t: t, h: h, srv: srv}
}

func (c *capHarness) render() string {
	c.t.Helper()
	res, err := http.Get(c.srv.URL)
	if err != nil {
		c.t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m := capSidRE.FindStringSubmatch(string(b))
	if res.StatusCode != 200 || m == nil {
		c.t.Fatalf("dead render %d: %s", res.StatusCode, b)
	}
	return m[1]
}

func (c *capHarness) join(sid string, last int) (*websocket.Conn, string) {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(c.srv.URL, "http"), nil)
	if err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { _ = conn.CloseNow() })
	join := `{"t":"join","sid":"` + sid + `","fp":"` + capTpl.Fingerprint + `"`
	if last > 0 {
		join += `,"last":1`
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte(join+"}")); err != nil {
		c.t.Fatal(err)
	}
	_, b, err := conn.Read(ctx)
	if err != nil {
		c.t.Fatal(err)
	}
	return conn, string(b)
}

func (c *capHarness) waitCounts(sessions, detached int) {
	c.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if s, d := c.h.counts(); s == sessions && d == detached {
			return
		}
	}
	s, d := c.h.counts()
	c.t.Fatalf("sessions/detached = %d/%d, want %d/%d", s, d, sessions, detached)
}

func TestMaxSessionsEvictsLeastRecentlyDetached(t *testing.T) {
	c := newCapHarness(t, WithMaxSessions(2))
	a := c.render()
	conn, _ := c.join(a, 0)
	conn.Close(websocket.StatusNormalClosure, "")
	c.waitCounts(1, 1)

	c.render()
	c.waitCounts(2, 1)

	if sid := c.render(); sid == "" {
		t.Fatal("a detached session should have been evicted to make room")
	}
	c.waitCounts(2, 0)

	if sid := c.render(); sid != "" {
		t.Fatalf("over the cap with nothing detached, the page must be a dead render without a session; sid = %q", sid)
	}
	if _, f := c.join(a, 1); f != `{"d":{"code":"W6001","msg":"session limit reached"},"t":"err"}` {
		t.Fatalf("join of an evicted session when full: %s", f)
	}
}

func TestMaxDetachedEvictsOldest(t *testing.T) {
	c := newCapHarness(t, WithMaxDetached(1))
	a, b := c.render(), c.render()
	ca, _ := c.join(a, 0)
	cb, _ := c.join(b, 0)
	ca.Close(websocket.StatusNormalClosure, "")
	c.waitCounts(2, 1)
	cb.Close(websocket.StatusNormalClosure, "")
	c.waitCounts(1, 1)

	if _, f := c.join(b, 1); !strings.Contains(f, `"rec":"replay"`) {
		t.Fatalf("most recently detached session should resume: %s", f)
	}
	if _, f := c.join(a, 1); !strings.Contains(f, `"rec":"remount"`) {
		t.Fatalf("oldest detached session should have been evicted: %s", f)
	}
}

type panicView struct{}

func (panicView) Mount(*Ctx) error                      { panic("mount bug") }
func (panicView) RenderSlots(*slot.Track) slot.Rendered { return slot.Rendered{Template: capTpl} }

func TestMountPanicDoesNotLeakSession(t *testing.T) {
	h := New(func() Component { return panicView{} }, WithMaxSessions(1))
	func() {
		defer func() { _ = recover() }()
		_, _, _ = h.mount(httptest.NewRequest("GET", "/", nil), nil)
	}()
	if s, _ := h.counts(); s != 0 {
		t.Fatalf("sessions after a Mount panic = %d", s)
	}
}
