package live_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live"
)

// topic is a pub/sub source shaped like pubsub.Topic[string].
type topic struct {
	mu        sync.Mutex
	subs      map[int]func(string)
	next      int
	cancelled atomic.Int32
}

func (t *topic) Subscribe(ctx context.Context, fn func(string)) (func(), error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.subs == nil {
		t.subs = map[int]func(string){}
	}
	id := t.next
	t.next++
	t.subs[id] = fn
	return func() {
		t.mu.Lock()
		delete(t.subs, id)
		t.mu.Unlock()
		t.cancelled.Add(1)
	}, nil
}

func (t *topic) Publish(v string) {
	t.mu.Lock()
	var fns []func(string)
	for _, fn := range t.subs {
		fns = append(fns, fn)
	}
	t.mu.Unlock()
	for _, fn := range fns {
		fn(v)
	}
}

func (t *topic) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.subs)
}

var boardTpl = tpl([]string{`<p><!--f0-->`, `<!--/f0--></p><i><!--f1-->`, `<!--/f1--></i>`}, []slot.SlotKind{slot.Text, slot.Text}, []string{"", ""})

type board struct {
	Notes     []string
	Draft     live.Local[string]
	Open      live.Shared[bool]
	recovered string
	topic     *topic
	mounts    *atomic.Int32
	entered   chan struct{}
	release   chan struct{}
}

func (b *board) Mount(c *live.Ctx) error {
	b.mounts.Add(1)
	return live.Subscribe(c, b.topic, func(c *live.Ctx, note string) error {
		if note == "fail" {
			return errors.New("bad note")
		}
		b.Notes = append(b.Notes, note)
		return nil
	})
}

func (b *board) Recover(c *live.Ctx, r live.Recovery) error {
	r.Signal(&b.Draft)
	r.Signal(&b.Open)
	b.recovered = r.Form("title") + "@" + r.URL
	return nil
}

func (b *board) CrestSignals() []any { return []any{&b.Draft, &b.Open} }

func (b *board) RenderSlots(t *slot.Track) slot.Rendered {
	return slot.Rendered{
		Template: boardTpl,
		Dynamic:  map[int]any{0: strings.Join(b.Notes, ","), 1: b.recovered},
		Signals:  map[int]any{0: b.Draft.Get(), 1: b.Open.Get()},
		Handlers: map[string]slot.Handler{
			"h0": func(ctx context.Context) error {
				title := slot.Form(ctx).Get("title")
				if title == "" {
					return &slot.FieldError{Field: "title", Msg: "is required"}
				}
				b.Notes = append(b.Notes, title)
				return nil
			},
			"h1": func(ctx context.Context) error { b.topic.Publish("from-action"); return nil },
			"h2": func(ctx context.Context) error { b.entered <- struct{}{}; <-b.release; return nil },
			"h3": func(ctx context.Context) error { b.Open.Set(false); return nil },
		},
	}
}

type boardHarness struct {
	*harness
	topic            *topic
	entered, release chan struct{}
}

func newBoardHarness(t *testing.T, opts ...live.Option) *boardHarness {
	t.Helper()

	bh := &boardHarness{harness: &harness{t: t}, topic: &topic{}, entered: make(chan struct{}), release: make(chan struct{})}
	mux := http.NewServeMux()
	mux.Handle("/page", live.New(func() live.Component {
		return &board{topic: bh.topic, mounts: &bh.mounts, entered: bh.entered, release: bh.release}
	}, opts...))
	bh.srv = httptest.NewServer(mux)
	t.Cleanup(bh.srv.Close)
	return bh
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestRemountRecoversClientState(t *testing.T) {
	h := newBoardHarness(t)
	c := h.join(map[string]any{
		"sid": "gone.sig", "fp": boardTpl.Fingerprint, "url": "/page?x=1",
		"sig":  map[string]any{"0": "Fix login", "1": true, "7": "ignored"},
		"form": map[string]any{"title": "Fix login"},
	})
	var f struct {
		Rec string
		D   map[string]json.RawMessage
	}
	if err := json.Unmarshal([]byte(h.recv(c)), &f); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if f.Rec != "remount" || string(f.D["1"]) != `"Fix login@/page?x=1"` || string(f.D["sig"]) != `{"0":"Fix login","1":true}` {
		t.Fatalf("remount = %+v", f)
	}
}

func TestFingerprintChangeRerenders(t *testing.T) {
	h := newBoardHarness(t, live.WithSecret([]byte("k")))
	_, sid, _ := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": "older-build"})
	if f := h.recv(c); !strings.Contains(f, `"rec":"rerender"`) || !strings.Contains(f, `"p":{`) {
		t.Fatalf("join with an old fingerprint: %s", f)
	}
	if h.mounts.Load() != 1 {
		t.Fatal("a rerender must not run Mount again")
	}
}

func TestFormEventsAndFieldErrors(t *testing.T) {
	h := newBoardHarness(t)
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.recv(c)
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h0", "form": map[string]any{"title": "Ship"}})
	h.expect(c, `{"d":{"0":"Ship"},"ref":1,"seq":2,"t":"diff"}`)
	h.send(c, map[string]any{"t": "evt", "ref": 2, "h": "h0", "form": map[string]any{"title": ""}})
	h.expect(c, `{"d":{},"err":{"code":"W6010","field":"title","msg":"is required"},"ref":2,"seq":3,"t":"diff"}`)

	// The client set Open optimistically and typed a draft: the diff carries
	// the server's values for both, though neither changed on the server.
	h.send(c, map[string]any{"t": "evt", "ref": 3, "h": "h0", "form": map[string]any{"title": "Ops"}, "sig": map[string]any{"0": "typed", "1": true, "9": 1}})
	h.expect(c, `{"d":{"0":"Ship,Ops","sig":{"0":"","1":false}},"ref":3,"seq":4,"t":"diff"}`)
}

// TestSharedSignalSetLocallyIsReasserted: a local op opened the dialog, so
// the server never heard of it. The next event's "state" says so, and the
// action's Set(false) reaches the client though the server's value did not
// change. The Local draft in "state" is the client's own and is not sent back.
func TestSharedSignalSetLocallyIsReasserted(t *testing.T) {
	h := newBoardHarness(t)
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.recv(c)
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h3", "state": map[string]any{"0": "typed", "1": true, "9": 1}})
	h.expect(c, `{"d":{"sig":{"1":false}},"ref":1,"seq":2,"t":"diff"}`)
	h.send(c, map[string]any{"t": "evt", "ref": 2, "h": "h3", "state": map[string]any{"0": "typed", "1": false}})
	h.expect(c, `{"d":{},"ref":2,"seq":3,"t":"diff"}`)
}

func TestSubscribe(t *testing.T) {
	h := newBoardHarness(t, live.WithSecret([]byte("k")), live.WithGrace(time.Minute))
	_, sid, fp := h.deadRender()
	if h.topic.count() != 1 {
		t.Fatalf("subscribers = %d", h.topic.count())
	}

	// A message before the first attach makes the dead render stale.
	h.topic.Publish("early")
	time.Sleep(50 * time.Millisecond)
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	if f := h.recv(c); !strings.Contains(f, `"rec":"rerender"`) || !strings.Contains(f, `"0":"early"`) {
		t.Fatalf("first attach after a message: %s", f)
	}

	h.topic.Publish("a")
	h.expect(c, `{"d":{"0":"early,a"},"seq":2,"t":"diff"}`)

	// Publishing from inside an action is delivered after it, not deadlocked.
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h1"})
	h.expect(c, `{"d":{},"ref":1,"seq":3,"t":"diff"}`)
	h.expect(c, `{"d":{"0":"early,a,from-action"},"seq":4,"t":"diff"}`)

	h.topic.Publish("fail")
	h.expect(c, `{"d":{},"err":{"code":"W6008","msg":"subscription handler failed"},"seq":5,"t":"diff"}`)

	// Messages while detached land in the replay ring.
	c.Close(websocket.StatusNormalClosure, "")
	time.Sleep(50 * time.Millisecond)
	h.topic.Publish("offline")
	time.Sleep(50 * time.Millisecond)
	c = h.join(map[string]any{"sid": sid, "fp": fp, "last": 5})
	h.expect(c, `{"frames":[{"d":{"0":"early,a,from-action,offline"},"seq":6,"t":"diff"}],"rec":"replay","seq":6,"t":"resume"}`)

	if h.mounts.Load() != 1 || h.topic.count() != 1 {
		t.Fatalf("mounts = %d, subscribers = %d", h.mounts.Load(), h.topic.count())
	}
}

func TestSubscriptionEndsWithSession(t *testing.T) {
	h := newBoardHarness(t, live.WithPendingTTL(30*time.Millisecond))
	h.deadRender()
	eventually(t, "the pending session to expire and unsubscribe", func() bool {
		return h.topic.count() == 0 && h.topic.cancelled.Load() == 1
	})
}

func TestSubscriptionOverflowEvicts(t *testing.T) {
	h := newBoardHarness(t, live.WithMailbox(4))
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.recv(c)
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h2"})
	<-h.entered
	for range 5 {
		h.topic.Publish("flood")
	}
	close(h.release)
	h.recv(c)
	h.expect(c, `{"d":{"code":"W6002","msg":"subscription backlog overflowed"},"t":"err"}`)
	eventually(t, "the flooded session to unsubscribe", func() bool { return h.topic.count() == 0 })
}

// A client that misses a failed action's diff must get its err on replay,
// or it never rolls back its optimistic ops.
func TestReplayKeepsActionErrors(t *testing.T) {
	h := newBoardHarness(t, live.WithSecret([]byte("k")), live.WithGrace(time.Minute))
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.recv(c)
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h0", "form": map[string]any{"title": ""}})
	diff := h.expect(c, `{"d":{},"err":{"code":"W6010","field":"title","msg":"is required"},"ref":1,"seq":2,"t":"diff"}`)
	c.Close(websocket.StatusNormalClosure, "")

	c = h.join(map[string]any{"sid": sid, "fp": fp, "last": 1})
	h.expect(c, `{"frames":[`+diff+`],"rec":"replay","seq":2,"t":"resume"}`)
}

// A client that applies a failed action's diff and drops before reading
// anything else must already hold the err: rejoining with that seq replays
// nothing.
func TestActionErrorArrivesWithItsDiff(t *testing.T) {
	h := newBoardHarness(t, live.WithSecret([]byte("k")), live.WithGrace(time.Minute))
	_, sid, fp := h.deadRender()
	c := h.join(map[string]any{"sid": sid, "fp": fp})
	h.recv(c)
	h.send(c, map[string]any{"t": "evt", "ref": 1, "h": "h0", "form": map[string]any{"title": ""}})
	if f := h.recv(c); !strings.Contains(f, `"seq":2`) || !strings.Contains(f, `"W6010"`) {
		t.Fatalf("frame with seq 2 lacks the action's err: %s", f)
	}
	c.Close(websocket.StatusNormalClosure, "")

	c = h.join(map[string]any{"sid": sid, "fp": fp, "last": 2})
	h.expect(c, `{"frames":[],"rec":"replay","seq":2,"t":"resume"}`)
}
