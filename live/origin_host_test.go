package live_test

import (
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

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/live"
)

// newHostHarness serves a Live page whose requests take their Host from the
// X-Test-Host header, so one test server can stand in for several tenants.
func newHostHarness(t *testing.T, opts ...live.Option) *harness {
	t.Helper()
	h := &harness{t: t}
	mux := http.NewServeMux()
	mux.Handle("/page", live.New(func() live.Component { return &page{mounts: &h.mounts} }, opts...))
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if host := r.Header.Get("X-Test-Host"); host != "" {
			r.Host = host
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *harness) renderAt(hdr http.Header) (sid, fp string) {
	h.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+"/page", nil)
	for k, v := range hdr {
		req.Header[k] = v
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	m := sidRE.FindStringSubmatch(string(b))
	if res.StatusCode != 200 || m == nil {
		h.t.Fatalf("dead render %d: %s", res.StatusCode, b)
	}
	return m[1], fpRE.FindStringSubmatch(string(b))[1]
}

// wsStatus is the HTTP status of a WebSocket upgrade with Origin origin.
func (h *harness) wsStatus(origin string) int {
	h.t.Helper()
	c, res, err := h.dial(http.Header{"Origin": {origin}})
	if err == nil {
		_ = c.CloseNow()
		return http.StatusSwitchingProtocols
	}
	if res == nil {
		h.t.Fatalf("upgrade with Origin %q: %v", origin, err)
	}
	return res.StatusCode
}

// sseStatus is the HTTP status of a fresh SSE join with Origin origin.
func (h *harness) sseStatus(origin, fp string) int {
	h.t.Helper()
	b, _ := json.Marshal(map[string]any{"t": "join", "fp": fp})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+"/page", bytes.NewReader(b))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", origin)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestOriginMatrix(t *testing.T) {
	var calls atomic.Int32
	partner := func(r *http.Request, o *url.URL) bool {
		calls.Add(1)
		return o.Hostname() == "partner.example"
	}
	type want struct{ ws, sse, post int }
	allow := want{http.StatusSwitchingProtocols, http.StatusOK, http.StatusAccepted}
	deny := want{http.StatusForbidden, http.StatusForbidden, http.StatusForbidden}
	cases := []struct {
		name      string
		opts      []live.Option
		origin    string
		want      want
		wantCalls int32
	}{
		{"same origin", nil, "", allow, 0},
		{"cross origin by default", nil, "http://partner.example", deny, 0},
		{"same origin with check", []live.Option{live.WithOriginCheck(partner)}, "", allow, 0},
		{"check allows", []live.Option{live.WithOriginCheck(partner)}, "https://partner.example:8443", allow, 3},
		{"check denies", []live.Option{live.WithOriginCheck(partner)}, "http://evil.example", deny, 3},
		{"pattern before check", []live.Option{live.WithOriginPatterns("*.static.example"), live.WithOriginCheck(partner)}, "https://a.static.example", allow, 0},
		{"unparsable origin", []live.Option{live.WithOriginCheck(partner)}, "http://%zz", deny, 0},
		{"origin without host", []live.Option{live.WithOriginCheck(partner)}, "null", deny, 0},
		{"empty host", []live.Option{live.WithOriginCheck(partner)}, "http://", deny, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls.Store(0)
			h := newHostHarness(t, append([]live.Option{live.WithSecret([]byte("k"))}, tc.opts...)...)
			origin := tc.origin
			if origin == "" {
				origin = h.srv.URL
			}
			sid, fp := h.renderAt(nil)
			s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, nil).open()
			var got want
			got.post, _ = h.postEvt(s.c, map[string]any{"ref": 1, "h": "h0"}, http.Header{"Origin": {origin}})
			got.ws = h.wsStatus(origin)
			got.sse = h.sseStatus(origin, fp)
			if got != tc.want {
				t.Fatalf("Origin %q: ws/sse/post = %v, want %v", origin, got, tc.want)
			}
			if n := calls.Load(); n != tc.wantCalls {
				t.Fatalf("Origin %q: check called %d times, want %d", origin, n, tc.wantCalls)
			}
		})
	}
}

func TestHostBindingRejectsReplayOnAnotherHost(t *testing.T) {
	authCookie := live.WithSessionBinding(func(r *http.Request) string {
		c, err := r.Cookie("auth")
		if err != nil {
			return ""
		}
		return c.Value
	})
	for name, opts := range map[string][]live.Option{
		"anonymous":     {live.WithHostBinding()},
		"authenticated": {live.WithHostBinding(), authCookie},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHostHarness(t, append([]live.Option{live.WithSecret([]byte("k"))}, opts...)...)
			at := func(host string) http.Header {
				return http.Header{"X-Test-Host": {host}, "Cookie": {"auth=alice"}}
			}
			const mismatch = `{"d":{"code":"W6007","msg":"session belongs to another auth session"},"t":"err"}`

			sid, fp := h.renderAt(at("tenant-a.example.com"))

			c, _, err := h.dial(at("tenant-b.example.com"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.CloseNow() })
			h.send(c, map[string]any{"t": "join", "sid": sid, "fp": fp})
			h.expect(c, mismatch)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, _, err = c.Read(ctx)
			cancel()
			if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Fatalf("ws join on tenant-b: close = %v, want policy violation", err)
			}

			h.openSSE(map[string]any{"sid": sid, "fp": fp}, at("tenant-b.example.com")).expect("", mismatch)
			if n := h.mounts.Load(); n != 1 {
				t.Fatalf("a rejected join must not mount; mounts = %d", n)
			}

			s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, at("TENANT-A.EXAMPLE.COM:443")).open()
			if code, body := h.postEvt(s.c, map[string]any{"ref": 1, "h": "h0"}, at("tenant-b.example.com")); code != http.StatusForbidden || !strings.Contains(body, "W6007") {
				t.Fatalf("POST on tenant-b: %d %s", code, body)
			}
			if code, body := h.postEvt(s.c, map[string]any{"ref": 1, "h": "h0"}, at("tenant-a.example.com.")); code != http.StatusAccepted {
				t.Fatalf("POST on tenant-a: %d %s", code, body)
			}
			s.cancel()

			c, _, err = h.dial(at("TENANT-A.EXAMPLE.COM:443"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.CloseNow() })
			h.send(c, map[string]any{"t": "join", "sid": sid, "fp": fp})
			if f := h.recv(c); strings.Contains(f, `"t":"err"`) || strings.Contains(f, "remount") {
				t.Fatalf("ws join on tenant-a: %s", f)
			}
			if n := h.mounts.Load(); n != 1 {
				t.Fatalf("joins on tenant-a must resume, not remount; mounts = %d", n)
			}
		})
	}
}

func TestHostBindingKeepsAuthBindingForEviction(t *testing.T) {
	h, lh := newPageHarness(t, live.WithSecret([]byte("k")), live.WithHostBinding(), live.WithSessionBinding(func(r *http.Request) string {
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
	res.Body.Close()
	if n := lh.EvictBinding("alice"); n != 1 {
		t.Fatalf("EvictBinding(alice) = %d, want 1", n)
	}
}
