package live_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"fletch.page/crest/slot"
	"fletch.page/live"
)

type tenantKey struct{}
type requestTenantKey struct{}

type detachedObserver struct{ recorder }

func (o *detachedObserver) StartEvent(_ context.Context, view, event string) (context.Context, func(error)) {
	return o.recorder.StartEvent(context.Background(), view, event)
}

// Show both lookups in each frame, including the render after the span ends.
func tenantValues(c *live.Ctx) string {
	return fmt.Sprintf("%v/%v/%v", c.Value(tenantKey{}), c.Context.Value(tenantKey{}), c.Value(spanKey{}))
}

type tenantView struct {
	ctx   context.Context
	topic *topic
	seen  string
}

func (v *tenantView) Mount(c *live.Ctx) error {
	v.ctx = c.Context
	v.seen = tenantValues(c)
	if v.topic == nil {
		return nil
	}
	return live.Subscribe(c, v.topic, func(c *live.Ctx, _ string) error {
		v.seen = tenantValues(c)
		return nil
	})
}

func (v *tenantView) HandleEvent(c *live.Ctx, _ string, _ json.RawMessage) error {
	v.seen = tenantValues(c)
	return nil
}

func (v *tenantView) RenderSlots(t *slot.Track) slot.Rendered {
	return slot.Rendered{Template: spanTpl, Dynamic: map[int]any{0: v.seen + "|" + tenantValues(t.Context().(*live.Ctx))}, Handlers: map[string]slot.Handler{
		"h0": func(ctx context.Context) error { v.seen = tenantValues(ctx.(*live.Ctx)); return nil },
	}}
}

func TestSessionContextReconnect(t *testing.T) {
	var calls atomic.Int32
	src := &topic{}
	lh := live.New(func() live.Component { return &tenantView{topic: src} }, live.WithObserver(&detachedObserver{}), live.WithHostBinding(),
		live.WithSessionBinding(func(r *http.Request) string { return r.Header.Get("Auth") }),
		live.WithSessionContext(func(base context.Context, r *http.Request) (context.Context, error) {
			calls.Add(1)
			base = context.WithValue(base, spanKey{}, "session")
			tenant := r.Header.Get("Tenant")
			if tenant == "" {
				tenant = "alpha"
			}
			return context.WithValue(base, tenantKey{}, tenant), nil
		}))
	h := &harness{t: t, srv: httptest.NewServer(lh)}
	t.Cleanup(h.srv.Close)
	defer func() { _ = lh.Shutdown(t.Context()) }()
	body, sid, fp := h.deadRender()
	if !strings.Contains(body, "alpha/alpha/mount|alpha/alpha/session") {
		t.Fatal(body)
	}
	join := map[string]any{"sid": sid, "fp": fp}
	ws := h.join(join)
	h.recv(ws)
	h.send(ws, map[string]any{"t": "push", "n": "save"})
	if got := h.recv(ws); !strings.Contains(got, "alpha/alpha/event push:save|alpha/alpha/session") {
		t.Fatal(got)
	}
	_ = ws.CloseNow()
	eventually(t, "detach", func() bool { return lh.Stats().Detached == 1 })
	s := h.openSSE(join, http.Header{"Tenant": {"beta"}}).open()
	if got := s.next().data; !strings.Contains(got, "alpha/alpha/event push:save") {
		t.Fatal(got)
	}
	h.postEvt(s.c, map[string]any{"h": "h0"}, nil)
	if got := s.next().data; !strings.Contains(got, "alpha/alpha/event h0|alpha/alpha/session") {
		t.Fatal(got)
	}
	src.Publish("note")
	if got := s.next().data; !strings.Contains(got, "alpha/alpha/event subscribe|alpha/alpha/session") {
		t.Fatal(got)
	}
	s.cancel()
	eventually(t, "detach", func() bool { return lh.Stats().Detached == 1 })
	ws = h.join(join)
	if got := h.recv(ws); !strings.Contains(got, "alpha/alpha/event subscribe") {
		t.Fatal(got)
	}
	if calls.Load() != 1 {
		t.Fatalf("extract calls on reconnect = %d", calls.Load())
	}
	remount := h.openSSE(map[string]any{"fp": fp, "url": "/spoof"}, http.Header{"Tenant": {"beta"}}).open()
	if got := remount.next().data; !strings.Contains(got, "beta/beta/mount|beta/beta/session") || calls.Load() != 2 {
		t.Fatalf("remount %s, calls %d", got, calls.Load())
	}
}

func TestSessionContextLifetime(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = context.WithValue(ctx, requestTenantKey{}, "acme")
	v := &tenantView{}
	lh := live.New(func() live.Component { return v }, live.WithSessionContext(func(base context.Context, r *http.Request) (context.Context, error) {
		if base != context.Background() {
			t.Fatalf("unexpected base %v", base)
		}
		values, stop := context.WithCancel(context.WithValue(base, tenantKey{}, r.Context().Value(requestTenantKey{})))
		stop()
		return values, nil
	}))
	w := httptest.NewRecorder()
	lh.ServeHTTP(w, httptest.NewRequestWithContext(ctx, "GET", "/", nil))
	cancel()
	if v.ctx == nil || v.ctx.Err() != nil || v.ctx.Value(tenantKey{}) != "acme" || v.ctx.Value(requestTenantKey{}) != nil {
		t.Fatalf("session context = %v", v.ctx)
	}
	if err := lh.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-v.ctx.Done():
	default:
		t.Fatal("session not cancelled")
	}
}

func TestSessionContextIsolation(t *testing.T) {
	lh := live.New(func() live.Component { return &tenantView{} }, live.WithSessionContext(func(base context.Context, r *http.Request) (context.Context, error) {
		return context.WithValue(base, tenantKey{}, r.Host), nil
	}))
	t.Cleanup(func() { _ = lh.Shutdown(context.Background()) })
	for _, host := range []string{"a.test", "b.test"} {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			w := httptest.NewRecorder()
			lh.ServeHTTP(w, httptest.NewRequest("GET", "http://"+host+"/", nil))
			if !strings.Contains(w.Body.String(), host+"/"+host+"/") {
				t.Fatal(w.Body.String())
			}
		})
	}
}

func TestSessionContextBinding(t *testing.T) {
	var calls atomic.Int32
	h := newHostHarness(t, live.WithHostBinding(),
		live.WithSessionBinding(func(r *http.Request) string { return r.Header.Get("Auth") }),
		live.WithSessionContext(func(base context.Context, r *http.Request) (context.Context, error) {
			calls.Add(1)
			return context.WithValue(base, tenantKey{}, r.Host), nil
		}))
	sid, fp := h.renderAt(http.Header{"X-Test-Host": {"a.test"}, "Auth": {"alice"}})
	for _, hdr := range []http.Header{{"X-Test-Host": {"b.test"}, "Auth": {"alice"}}, {"X-Test-Host": {"a.test"}, "Auth": {"bob"}}} {
		if got := h.openSSE(map[string]any{"sid": sid, "fp": fp}, hdr).next().data; !strings.Contains(got, "W6007") || calls.Load() != 1 {
			t.Fatalf("binding mismatch: %s, calls %d", got, calls.Load())
		}
	}
}

func TestSessionContextFailures(t *testing.T) {
	for _, tc := range []struct {
		err  error
		code int
		body string
	}{
		{nil, 500, "mount failed"}, {errors.New("private"), 500, "mount failed"}, {&live.StatusError{Code: 403, Err: errors.New("private")}, 403, "Forbidden"},
	} {
		o := &recorder{}
		lh := live.New(func() live.Component { t.Fatal("created view"); return nil },
			live.WithObserver(o),
			live.WithSessionContext(func(context.Context, *http.Request) (context.Context, error) { return nil, tc.err }))
		w := httptest.NewRecorder()
		lh.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		calls, _, _, _ := o.snapshot()
		if w.Code != tc.code || strings.TrimSpace(w.Body.String()) != tc.body || len(calls) != 0 || lh.Stats() != (live.Stats{}) {
			t.Fatalf("%d %s calls %v stats %+v", w.Code, w.Body, calls, lh.Stats())
		}
	}
}

func TestSessionContextNil(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("nil extractor accepted")
		}
	}()
	live.New(nil, live.WithSessionContext(nil))
}

func TestSessionContextSkipsShellAndProbe(t *testing.T) {
	h, lh := newPageHarness(t, live.WithSessionContext(func(context.Context, *http.Request) (context.Context, error) {
		t.Error("unexpected extraction")
		return nil, nil
	}))
	w := httptest.NewRecorder()
	lh.ServeHTTP(w, httptest.NewRequestWithContext(live.WithShell(t.Context(), live.Shell{}), "GET", "/", nil))
	if fp, ok := lh.Fingerprint(); !ok || fp != rootTpl.Fingerprint || w.Code != 200 || lh.Stats() != (live.Stats{}) {
		t.Fatalf("fp %q shell %d stats %+v", fp, w.Code, lh.Stats())
	}
	if got := h.recv(h.join(map[string]any{"probe": true})); !strings.Contains(got, `"t":"probe"`) {
		t.Fatal(got)
	}
}
