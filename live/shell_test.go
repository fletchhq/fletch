package live_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

var shellTpl = tpl([]string{`<p><!--f0-->`, `<!--/f0--></p>`}, []slot.SlotKind{slot.Text}, []string{""})

type shellView struct {
	N         int
	Draft     live.Local[string]
	shell     bool
	mounts    *atomic.Int32
	recovers  *atomic.Int32
	sawShell  *atomic.Bool
	recovered string
}

func (v *shellView) Mount(c *live.Ctx) error {
	v.mounts.Add(1)
	if live.IsShell(c) {
		v.sawShell.Store(true)
	}
	v.N = 7
	return nil
}

func (v *shellView) Recover(c *live.Ctx, r live.Recovery) error {
	v.recovers.Add(1)
	r.Signal(&v.Draft)
	return nil
}

func (v *shellView) CrestSignals() []any { return []any{&v.Draft} }

func (v *shellView) RenderSlots(t *slot.Track) slot.Rendered {
	return slot.Rendered{
		Template: shellTpl,
		Dynamic:  map[int]any{0: strconv.Itoa(v.N) + v.Draft.Get()},
		Signals:  map[int]any{0: v.Draft.Get()},
		Handlers: map[string]slot.Handler{"h0": func(context.Context) error { v.N++; return nil }},
	}
}

type shellHarness struct {
	*harness
	recovers atomic.Int32
	sawShell atomic.Bool
	lh       *live.Handler
}

// newShellHarness serves /page; the test header X-Shell asks for a shell
// (value "empty" for an empty one) and X-Trust marks the Origin trusted,
// as root fletch does from its own config.
func newShellHarness(t *testing.T, opts ...live.Option) *shellHarness {
	t.Helper()
	sh := &shellHarness{harness: &harness{t: t}}
	opts = append([]live.Option{live.WithCSRFToken(func(*http.Request) string { return "tok" }), live.WithBuildID("b1")}, opts...)
	sh.lh = live.New(func() live.Component {
		return &shellView{mounts: &sh.mounts, recovers: &sh.recovers, sawShell: &sh.sawShell}
	}, opts...)
	sh.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if v := r.Header.Get("X-Shell"); v != "" {
			ctx = live.WithShell(ctx, live.Shell{Endpoint: "https://app.example.com/_fletch/live/page", Credentials: true, Empty: v == "empty", Build: "b1"})
		}
		if r.Header.Get("X-Trust") != "" {
			ctx = live.TrustOrigin(ctx)
		}
		sh.lh.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(sh.srv.Close)
	return sh
}

func (sh *shellHarness) get(hdr http.Header) (*http.Response, string) {
	sh.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, sh.srv.URL+"/page", nil)
	req.Header = hdr
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		sh.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

func TestShellRender(t *testing.T) {
	sh := newShellHarness(t)
	res, body := sh.get(http.Header{"X-Shell": {"1"}})
	if res.StatusCode != 200 {
		t.Fatalf("shell = %d", res.StatusCode)
	}
	root := `<div data-f-live data-f-sid="" data-f-endpoint="https://app.example.com/_fletch/live/page" data-f-fp="` + shellTpl.Fingerprint + `" data-f-sig="{&#34;0&#34;:&#34;&#34;}" data-f-proto="2" data-f-build="b1" data-f-cred="include"><p><!--f0-->7<!--/f0--></p></div>`
	if !strings.Contains(body, root) {
		t.Fatalf("shell root:\n got %s\nwant %s", body, root)
	}
	for _, bad := range []string{"data-f-csrf", "data-f-transport", `data-f-sid="ey`, "tok"} {
		if strings.Contains(body, bad) {
			t.Errorf("shell contains %q:\n%s", bad, body)
		}
	}
	if cc := res.Header.Get("Cache-Control"); cc != "public, max-age=0, must-revalidate" {
		t.Errorf("Cache-Control = %q", cc)
	}
	if c := res.Header.Values("Set-Cookie"); len(c) != 0 {
		t.Errorf("shell set cookies %v", c)
	}
	if sh.mounts.Load() != 1 || !sh.sawShell.Load() {
		t.Errorf("mounts %d, IsShell seen %v", sh.mounts.Load(), sh.sawShell.Load())
	}
	if st := sh.lh.Stats(); st.Active != 0 || st.Detached != 0 {
		t.Fatalf("a shell left a session: %+v", st)
	}

	_, body = sh.get(http.Header{"X-Shell": {"empty"}})
	if sh.mounts.Load() != 1 || !strings.Contains(body, `data-f-fp="" data-f-sig="{}" data-f-proto="2"`) || strings.Contains(body, "<p>") {
		t.Fatalf("empty shell ran Mount (%d) or rendered: %s", sh.mounts.Load(), body)
	}

	_, body = sh.get(nil)
	if !strings.Contains(body, `data-f-proto="2"`) || !strings.Contains(body, `data-f-csrf="tok"`) || strings.Contains(body, `data-f-sid=""`) {
		t.Fatalf("a normal dead render changed: %s", body)
	}
}

func (sh *shellHarness) postJoin(join map[string]any, hdr http.Header) (*http.Response, string) {
	sh.t.Helper()
	join["t"] = "join"
	b, _ := json.Marshal(join)
	req, _ := http.NewRequest(http.MethodPost, sh.srv.URL+"/page", bytes.NewReader(b))
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header[k] = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		sh.t.Fatal(err)
	}
	defer res.Body.Close()
	out, _ := io.ReadAll(res.Body)
	return res, string(out)
}

func TestProtocolMismatch(t *testing.T) {
	sh := newShellHarness(t)
	c := sh.join(map[string]any{"sid": "", "v": 1})
	want := `{"d":{"code":"W6015","msg":"runtime protocol 1, backend 2: redeploy the static site"},"t":"err"}`
	sh.expect(c, want)
	_, _, err := c.Read(context.Background())
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("close = %v, want 1008", err)
	}
	res, body := sh.postJoin(map[string]any{"v": 3}, nil)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, `"code":"W6015"`) || !strings.Contains(body, "runtime protocol 3, backend 2") {
		t.Fatalf("SSE mismatch = %d %s", res.StatusCode, body)
	}
	if sh.mounts.Load() != 0 {
		t.Fatal("a refused join ran Mount")
	}
	c = sh.join(map[string]any{"sid": "", "v": live.Protocol, "fp": shellTpl.Fingerprint})
	if f := sh.recv(c); !strings.Contains(f, `"rec":"remount"`) {
		t.Fatalf("matching protocol join = %s", f)
	}
}

func TestProbeNeverMounts(t *testing.T) {
	sh := newShellHarness(t)
	c := sh.join(map[string]any{"probe": true, "v": live.Protocol})
	sh.expect(c, `{"build":"b1","proto":2,"t":"probe"}`)
	res, body := sh.postJoin(map[string]any{"probe": true, "v": live.Protocol}, nil)
	if res.StatusCode != 200 || !strings.Contains(body, `data: {"build":"b1","proto":2,"t":"probe"}`) {
		t.Fatalf("SSE probe = %d %s", res.StatusCode, body)
	}
	res, _ = sh.postJoin(map[string]any{"probe": true, "v": live.Protocol}, http.Header{"Origin": {"https://evil.example"}})
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("probe from a foreign origin = %d", res.StatusCode)
	}
	if res, body := sh.postJoin(map[string]any{"probe": true, "v": 1}, nil); res.StatusCode != http.StatusConflict || !strings.Contains(body, "W6015") {
		t.Fatalf("probe with an old protocol = %d %s", res.StatusCode, body)
	}
	if sh.mounts.Load() != 0 {
		t.Fatalf("probes ran Mount %d times", sh.mounts.Load())
	}
}

func TestTrustOrigin(t *testing.T) {
	sh := newShellHarness(t)
	foreign := http.Header{"Origin": {"https://example.com"}}
	if _, resp, err := sh.dial(foreign); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("untrusted cross-origin socket: %v", err)
	}
	trusted := http.Header{"Origin": {"https://example.com"}, "X-Trust": {"1"}}
	c, _, err := sh.dial(trusted)
	if err != nil {
		t.Fatalf("trusted cross-origin socket: %v", err)
	}
	c.CloseNow()
	if res, _ := sh.postJoin(map[string]any{"probe": true, "v": 2}, trusted); res.StatusCode != 200 {
		t.Fatalf("trusted cross-origin SSE = %d", res.StatusCode)
	}
}

func TestRecoverGatedByFingerprint(t *testing.T) {
	sh := newShellHarness(t)
	c := sh.join(map[string]any{"sid": "", "v": 2, "fp": shellTpl.Fingerprint, "sig": map[string]any{"0": "draft"}})
	f := sh.recv(c)
	if sh.recovers.Load() != 1 || !strings.Contains(f, `"0":"7draft"`) || strings.Contains(f, `"stale"`) {
		t.Fatalf("matching fp: recovers %d frame %s", sh.recovers.Load(), f)
	}
	c.CloseNow()

	c = sh.join(map[string]any{"sid": "", "v": 2, "fp": "an-older-template", "sig": map[string]any{"0": "draft"}})
	f = sh.recv(c)
	if sh.recovers.Load() != 1 || !strings.Contains(f, `"0":"7"`) || !strings.Contains(f, `"stale":true`) || !strings.Contains(f, `"rec":"remount"`) {
		t.Fatalf("changed fp: recovers %d frame %s", sh.recovers.Load(), f)
	}
	c.CloseNow()

	c = sh.join(map[string]any{"sid": "", "v": 2, "sig": map[string]any{"0": "draft"}})
	f = sh.recv(c)
	if sh.recovers.Load() != 1 || strings.Contains(f, `"stale"`) {
		t.Fatalf("no fp: recovers %d frame %s", sh.recovers.Load(), f)
	}
}
