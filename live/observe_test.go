package live_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

type spanKey struct{}

type recorder struct {
	mu      sync.Mutex
	calls   []string
	ends    []error
	session []string
	mem     [][2]int64
	// Running sums of the reported changes.
	active, detached int
	memTotal         int64
}

func (r *recorder) add(s string) {
	r.mu.Lock()
	r.calls = append(r.calls, s)
	r.mu.Unlock()
}

func (r *recorder) StartMount(ctx context.Context, view string) (context.Context, func(error)) {
	r.add("mount " + view)
	return context.WithValue(ctx, spanKey{}, "mount"), func(err error) {
		r.mu.Lock()
		r.ends = append(r.ends, err)
		r.mu.Unlock()
	}
}

func (r *recorder) StartEvent(ctx context.Context, view, event string) (context.Context, func(error)) {
	r.add("event " + view + " " + event)
	return context.WithValue(ctx, spanKey{}, "event "+event), func(err error) {
		r.mu.Lock()
		r.ends = append(r.ends, err)
		r.mu.Unlock()
	}
}

func (r *recorder) SessionChanged(view, change string, dActive, dDetached int) {
	r.mu.Lock()
	r.active += dActive
	r.detached += dDetached
	r.session = append(r.session, view+" "+change+" "+string(rune('0'+r.active))+string(rune('0'+r.detached)))
	r.mu.Unlock()
}

func (r *recorder) SessionMemory(view string, sessionBytes, dBytes int64) {
	r.mu.Lock()
	r.memTotal += dBytes
	r.mem = append(r.mem, [2]int64{sessionBytes, r.memTotal})
	r.mu.Unlock()
}

func (r *recorder) snapshot() (calls []string, ends []error, session []string, mem [][2]int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls), slices.Clone(r.ends), slices.Clone(r.session), slices.Clone(r.mem)
}

var spanTpl = tpl([]string{`<p><!--f0-->`, `<!--/f0--></p>`}, []slot.SlotKind{slot.Text}, []string{""})

type spanView struct {
	Seen  []string
	Notes []string
	ctx   *live.Ctx
	query *string
}

func (v *spanView) Mount(c *live.Ctx) error {
	v.ctx = c
	*v.query = c.Request().URL.RawQuery
	v.Seen = append(v.Seen, value(c))
	return nil
}

func value(ctx context.Context) string {
	s, _ := ctx.Value(spanKey{}).(string)
	return s
}

func (v *spanView) RenderSlots(t *slot.Track) slot.Rendered {
	return slot.Rendered{Template: spanTpl, Dynamic: map[int]any{0: strings.Join(v.Seen, ",")}, Handlers: map[string]slot.Handler{
		"h0": func(ctx context.Context) error {
			if ctx.Err() != nil {
				return errors.New("action context is cancelled")
			}
			v.Seen = append(v.Seen, value(ctx))
			return nil
		},
		"h1": func(ctx context.Context) error { return errors.New("boom") },
		"h2": func(ctx context.Context) error {
			v.Notes = append(v.Notes, strings.Repeat("x", 10000))
			return nil
		},
		// h3 reads the view's stored *Ctx from another goroutine while the
		// action runs: it sees the action's span, and under -race the read
		// does not race the session goroutine setting it.
		"h3": func(ctx context.Context) error {
			done := make(chan string)
			go func() { done <- value(v.ctx) }()
			v.Seen = append(v.Seen, "after:"+<-done)
			return nil
		},
	}}
}

func TestObserverAndStats(t *testing.T) {
	rec := &recorder{}
	var query string
	h := &harness{t: t}
	lh := live.New(func() live.Component { return &spanView{query: &query} },
		live.WithObserver(rec), live.WithGrace(100*time.Millisecond), live.WithSecret([]byte("k")))
	mux := http.NewServeMux()
	mux.Handle("/page", lh)
	h.srv = httptest.NewServer(mux)
	t.Cleanup(h.srv.Close)

	body, sid, fp := h.deadRender()
	if !strings.Contains(body, "<p><!--f0-->mount<!--/f0--></p>") {
		t.Fatalf("Mount did not see the observer's context:\n%s", body)
	}
	if st := lh.Stats(); st.Active != 1 || st.Detached != 0 || st.MemoryBytes <= 0 {
		t.Fatalf("stats after the dead render = %+v", st)
	}

	s := h.openSSE(map[string]any{"sid": sid, "fp": fp}, nil).open()
	s.expect("1", `{"d":{"fp":"`+fp+`"},"seq":1,"t":"mount"}`)
	h.postEvt(s.c, map[string]any{"ref": 1, "h": "h0"}, nil)
	s.expect("2", `{"d":{"0":"mount,event h0"},"ref":1,"seq":2,"t":"diff"}`)
	h.postEvt(s.c, map[string]any{"ref": 2, "h": "h1"}, nil)
	s.expect("3", `{"d":{},"err":{"code":"W6005","msg":"action failed"},"ref":2,"seq":3,"t":"diff"}`)
	h.postEvt(s.c, map[string]any{"ref": 3, "h": "h3"}, nil)
	s.expect("4", `{"d":{"0":"mount,event h0,after:event h3"},"ref":3,"seq":4,"t":"diff"}`)

	before := lh.Stats().MemoryBytes
	h.postEvt(s.c, map[string]any{"ref": 4, "h": "h2"}, nil)
	s.expect("5", `{"d":{},"ref":4,"seq":5,"t":"diff"}`)
	if grew := lh.Stats().MemoryBytes - before; grew < 10000 {
		t.Fatalf("a 10000-byte note grew the estimate by %d bytes", grew)
	}

	// Remount through SSE: the view sees the page's query without the join.
	s2 := h.openSSE(map[string]any{"sid": "gone.sig", "fp": fp}, nil).open()
	s2.next()
	if query != "x=1&y=2" {
		t.Fatalf("Request().URL.RawQuery = %q, want the page's own query", query)
	}

	s.cancel()
	s2.cancel()
	eventually(t, "both sessions to detach and expire", func() bool {
		st := lh.Stats()
		return st.Active == 0 && st.Detached == 0 && st.MemoryBytes == 0
	})
	eventually(t, "the observer to see both sessions end", func() bool {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		return rec.active == 0 && rec.detached == 0 && rec.memTotal == 0 && slices.Contains(rec.session, "live_test.spanView expire 00")
	})

	calls, ends, session, mem := rec.snapshot()
	view := "live_test.spanView"
	wantCalls := []string{"mount " + view, "event " + view + " h0", "event " + view + " h1", "event " + view + " h3", "event " + view + " h2", "mount " + view}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("calls = %q\nwant %q", calls, wantCalls)
	}
	if len(ends) != len(wantCalls) || ends[0] != nil || ends[1] != nil || ends[2] == nil || ends[2].Error() != "boom" {
		t.Fatalf("ends = %v", ends)
	}
	for _, want := range []string{view + " open 10", view + " attach 10", view + " open 20", view + " expire 00"} {
		if !slices.Contains(session, want) {
			t.Fatalf("session changes %q lack %q", session, want)
		}
	}
	if !slices.ContainsFunc(session, func(s string) bool { return strings.HasPrefix(s, view+" detach ") }) {
		t.Fatalf("session changes %q lack a detach", session)
	}
	if len(mem) == 0 || mem[0][0] <= 0 || mem[0][1] < mem[0][0] {
		t.Fatalf("memory reports = %v", mem)
	}
	if last := mem[len(mem)-1]; last != [2]int64{0, 0} {
		t.Fatalf("after both sessions expired the last memory report is %v, want the session ended and a total of 0", last)
	}
	if st := lh.Stats(); st.Evictions != 0 {
		t.Fatalf("expiry counted as eviction: %+v", st)
	}
}

func TestStatsCountEvictions(t *testing.T) {
	h, lh := newPageHarness(t, live.WithSecret([]byte("k")), live.WithMaxSessions(1))
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.recv(c)
	_ = c.CloseNow()
	eventually(t, "the session to detach", func() bool { return lh.Stats().Detached == 1 })
	h.deadRender()
	if st := lh.Stats(); st.Evictions != 1 || st.Active != 1 || st.Detached != 0 {
		t.Fatalf("stats = %+v", st)
	}
}
