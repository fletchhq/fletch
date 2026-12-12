package live

import (
	"container/list"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"fletch.page/crest/slot"
	"github.com/coder/websocket"
)

const replayBytes = 256 << 10

// session is one mounted view. After the dead render, only run's goroutine
// touches the view, the rendered tree, the socket, and the replay ring, so
// user code never needs a lock.
type session struct {
	h      *Handler
	id     string
	comp   Component
	vctx   *Ctx
	ctx    context.Context
	cancel context.CancelFunc
	mail   chan any

	view     string
	cur      slot.Rendered
	conn     transport
	attached bool
	// stale is set when the view changed before the first attach, so the
	// dead render the client holds is out of date.
	stale bool
	// staleMount is set when a remount's client was on another template;
	// shell is set on a session that renders a shell and then ends.
	staleMount bool
	shell      bool
	recoverErr error
	enc        *encoder
	seq        int
	base       int
	ring       []ringFrame
	ringSize   int
	timer      *time.Timer

	// elem is the session's entry in Handler.detached, and mem its last
	// memory estimate; both guarded by h.mu.
	elem *list.Element
	mem  int64

	// The subscription inbox: pub/sub goroutines append, run drains.
	subMu     sync.Mutex
	subQ      []func() error
	subOver   bool
	closed    bool
	unsubs    []func()
	subWake   chan struct{}
	closeOnce sync.Once

	events bucket

	// pushed holds PushEvent calls for the next frame; redirect is a
	// Redirect not yet sent; head is the view's Head after the dead render.
	pushed   [][]any
	redirect string
	head     template.HTML
	// bind is the session's WithSessionBinding key; guarded by h.mu.
	bind string
}

// ringFrame is the diff frame one sequence number sent.
type ringFrame struct {
	seq   int
	frame json.RawMessage
}

type attachMsg struct {
	conn    transport
	req     *http.Request
	join    clientMsg
	remount bool
}

type detachMsg struct{ conn transport }

// evtMsg is a client event. sig holds the client's values of the signals
// the event touched or binds, so the diff after the action re-asserts the
// server's values for them.
type evtMsg struct {
	conn transport
	ref  int
	h    string
	form url.Values
	sig  map[string]json.RawMessage
	// state holds the client's signals that are not in sig. Its values of
	// Shared signals join sig, so an action's Set always reaches a client that changed a
	// Shared signal on its own, as a local op does.
	state map[string]json.RawMessage
	// isPush marks a hook's pushEvent: push is its name and payload its
	// data, for the view's EventHandler; h is empty.
	isPush  bool
	push    string
	payload json.RawMessage
}

type subMsg struct{}

func newSession(h *Handler, r *http.Request) *session {
	return newSessionWithContext(context.Background(), h, r)
}

func newSessionWithContext(base context.Context, h *Handler, r *http.Request) *session {
	ctx, cancel := context.WithCancel(base)
	id := make([]byte, 16)
	rand.Read(id)
	comp := h.newView()
	s := &session{
		h:       h,
		id:      base64.RawURLEncoding.EncodeToString(id),
		view:    viewName(comp),
		comp:    comp,
		ctx:     ctx,
		cancel:  cancel,
		mail:    make(chan any, h.mailbox),
		subWake: make(chan struct{}, 1),
		bind:    h.authKey(r),
	}
	s.vctx = &Ctx{Context: ctx, req: r, s: s}
	return s
}

// close ends the session: its context is cancelled and its subscriptions
// are cancelled. It is safe to call more than once.
func (s *session) close() {
	s.closeOnce.Do(func() {
		s.cancel()
		s.subMu.Lock()
		s.closed = true
		unsubs := s.unsubs
		s.unsubs, s.subQ = nil, nil
		s.subMu.Unlock()
		for _, u := range unsubs {
			u()
		}
	})
}

// onClose runs cancel when the session ends, or now if it already has.
func (s *session) onClose(cancel func()) {
	s.subMu.Lock()
	if !s.closed {
		s.unsubs = append(s.unsubs, cancel)
		s.subMu.Unlock()
		return
	}
	s.subMu.Unlock()
	cancel()
}

// deliver queues a subscription message without blocking, so a publisher,
// even one running on this session's goroutine, never waits on it.
func (s *session) deliver(fn func() error) {
	s.subMu.Lock()
	if s.closed {
		s.subMu.Unlock()
		return
	}
	if len(s.subQ) >= s.h.mailbox {
		s.subOver = true
	} else {
		s.subQ = append(s.subQ, fn)
	}
	s.subMu.Unlock()
	select {
	case s.subWake <- struct{}{}:
	default:
	}
}

// sign returns id plus an HMAC over id and the auth session key it is
// bound to.
func (h *Handler) sign(id, bind string) string {
	mac := hmac.New(sha256.New, h.secret)
	mac.Write([]byte(id + "|" + bind))
	return id + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// verify returns the id of sid and whether its signature matches bind.
func (h *Handler) verify(sid, bind string) (string, bool) {
	id, _, ok := strings.Cut(sid, ".")
	if !ok || !validID(id) {
		return "", false
	}
	return id, hmac.Equal([]byte(h.sign(id, bind)), []byte(sid))
}

// validID reports whether id is a session id as newSession makes them, so
// an id can never contain the "|" that separates it from the binding.
func validID(id string) bool {
	b, err := base64.RawURLEncoding.Strict().DecodeString(id)
	return err == nil && len(b) == 16
}

// post delivers a control message, waiting for mailbox room.
func (s *session) post(ctx context.Context, m any) bool {
	select {
	case s.mail <- m:
		return true
	case <-s.ctx.Done():
		return false
	case <-ctx.Done():
		return false
	}
}

// offer delivers a user event without waiting; false means the mailbox is
// full and the event must not be silently dropped.
func (s *session) offer(m any) bool {
	select {
	case s.mail <- m:
		return true
	default:
		return false
	}
}

func (s *session) run() {
	s.timer = time.NewTimer(s.h.pendingTTL)
	defer s.timer.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-s.timer.C:
			if s.conn == nil {
				s.h.end(s, SessionExpire)
				return
			}
		case m := <-s.mail:
			if !s.handle(m) {
				return
			}
		case <-s.subWake:
			if !s.handle(subMsg{}) {
				return
			}
		}
	}
}

func (s *session) handle(m any) (alive bool) {
	defer func() {
		if r := recover(); r != nil {
			code, msg := "W6006", "session crashed"
			if r == errTooManyHandlers {
				code, msg = "W6012", "render bound too many handler refs"
			}
			if s.conn != nil {
				_ = writeErr(s.ctx, s.conn, 0, code, msg)
				s.conn.close(websocket.StatusInternalError, "session crashed")
			}
			s.h.end(s, SessionEvict)
			alive = false
		}
	}()
	switch m := m.(type) {
	case attachMsg:
		s.attach(m)
	case detachMsg:
		if m.conn == s.conn {
			s.conn = nil
			s.timer.Reset(s.h.grace)
			s.h.detach(s)
		}
	case evtMsg:
		if m.conn == s.conn {
			s.dispatch(m)
		}
	case subMsg:
		return s.drain()
	case closeMsg:
		s.closeWith(m)
		return false
	}
	return true
}

// drain runs the queued subscription messages and pushes one diff for the
// batch. A session whose inbox overflowed is evicted.
func (s *session) drain() bool {
	s.subMu.Lock()
	q, over := s.subQ, s.subOver
	s.subQ, s.subOver = nil, false
	s.subMu.Unlock()
	if over {
		if s.conn != nil {
			_ = writeErr(s.ctx, s.conn, 0, "W6002", "subscription backlog overflowed")
		}
		s.h.end(s, SessionEvict)
		if s.conn != nil {
			s.conn.close(websocket.StatusTryAgainLater, "subscription backlog overflowed")
		}
		return false
	}
	if len(q) == 0 {
		return true
	}
	var failed map[string]string
	_ = s.observeEvent("subscribe", func() error {
		for _, fn := range q {
			if err := s.call(fn); err != nil && failed == nil {
				failed = map[string]string{"code": "W6008", "msg": "subscription handler failed"}
			}
		}
		if failed != nil {
			return errors.New("live: subscription handler failed")
		}
		return nil
	})
	s.push(0, failed)
	return true
}

func (s *session) attach(m attachMsg) {
	if s.conn != nil && s.conn != m.conn {
		s.conn.close(websocket.StatusPolicyViolation, "replaced by a newer connection")
	}
	s.conn = m.conn
	s.vctx.req = m.req
	s.timer.Stop()
	s.h.attach(s, s.h.authKey(m.req))
	s.enc = newEncoder()
	j := m.join
	first := !s.attached
	s.attached = true
	switch {
	case m.remount:
		s.sendMount("remount", s.h.sign(s.id, s.h.bindingKey(m.req)))
		if s.recoverErr != nil {
			_ = writeErr(s.ctx, s.conn, 0, "W6009", "recover failed")
		}
	case j.FP != s.cur.Fingerprint:
		s.sendMount("rerender", "")
	case first && !s.stale:
		s.seq++
		s.base, s.ring, s.ringSize = s.seq, nil, 0
		s.write(mustJSON(s.withPushed(map[string]any{"t": "mount", "seq": s.seq, "d": map[string]any{"fp": s.cur.Fingerprint}})))
	case !first && j.Last != nil && s.canReplay(*j.Last):
		frames := []json.RawMessage{}
		for _, f := range s.ring {
			if f.seq > *j.Last {
				frames = append(frames, f.frame)
			}
		}
		s.write(mustJSON(map[string]any{"t": "resume", "rec": "replay", "seq": s.seq, "frames": frames}))
	default:
		s.sendMount("rerender", "")
	}
	s.flushRedirect()
	s.updateMemory()
}

// canReplay reports whether the ring holds every frame after last.
func (s *session) canReplay(last int) bool {
	if last < s.base || last > s.seq {
		return false
	}
	return last == s.seq || len(s.ring) > 0 && s.ring[0].seq <= last+1
}

// sendMount sends a full render. A remount also carries sid, the signed id
// of the new session, which the client joins with from then on.
func (s *session) sendMount(rec, sid string) {
	s.seq++
	s.base, s.ring, s.ringSize = s.seq, nil, 0
	d := s.enc.slots(&s.cur.Template, s.cur.Dynamic)
	d["fp"] = s.enc.tpl(&s.cur.Template)
	if sig := signalPatch(nil, s.cur.Signals); len(sig) > 0 {
		d["sig"] = sig
	}
	s.enc.flush(d)
	f := s.withPushed(map[string]any{"t": "mount", "seq": s.seq, "rec": rec, "d": d})
	if sid != "" {
		f["sid"] = sid
	}
	if s.staleMount {
		f["stale"] = true
		s.staleMount = false
	}
	s.write(mustJSON(f))
}

// dispatch runs one event's action and sends the diff, carrying the err
// when the action failed, so the client rolls back the optimistic ops it
// ran for that ref.
func (s *session) dispatch(m evtMsg) {
	if refused := s.admit(m); refused != nil {
		_ = s.conn.write(s.ctx, 0, errFrame(m.ref, refused))
		return
	}
	h, ok := s.cur.Handlers[m.h]
	if m.isPush {
		eh, can := s.comp.(EventHandler)
		ok = can && m.push != ""
		h = func(context.Context) error { return eh.HandleEvent(s.vctx, m.push, m.payload) }
	}
	if !ok {
		_ = writeErr(s.ctx, s.conn, m.ref, "W6004", "unknown handler "+m.h+m.push)
		return
	}
	if sig := s.clientSignals(m); len(sig) > 0 {
		s.cur.Signals = withClientSignals(s.cur.Signals, sig)
	}
	s.vctx.form = m.form
	name := m.h
	if m.isPush {
		name = "push:" + m.push
	}
	actErr := s.observeEvent(name, func() error { return s.call(func() error { return h(s.vctx) }) })
	s.vctx.form = nil
	var failed map[string]string
	var fe *slot.FieldError
	switch {
	case errors.As(actErr, &fe):
		failed = map[string]string{"code": "W6010", "msg": fe.Msg, "field": fe.Field}
	case actErr != nil:
		failed = map[string]string{"code": "W6005", "msg": "action failed"}
	}
	s.push(m.ref, failed)
}

// clientSignals is the event's sig plus the client's values of the view's
// Shared signals. Local signals the event did not touch stay out: the
// client owns them, and the server sends them only when its code changes
// them.
func (s *session) clientSignals(m evtMsg) map[string]json.RawMessage {
	src, ok := s.comp.(slot.SignalSource)
	if !ok || len(m.state) == 0 {
		return m.sig
	}
	out := maps.Clone(m.sig)
	for id, ref := range src.CrestSignals() {
		k := strconv.Itoa(id)
		raw, ok := m.state[k]
		if !ok || !slot.IsShared(ref) {
			continue
		}
		if _, touched := out[k]; touched {
			continue
		}
		if out == nil {
			out = map[string]json.RawMessage{}
		}
		out[k] = raw
	}
	return out
}

// withClientSignals returns cur with the client's values for known signal
// ids, the baseline the next signal patch is computed against.
func withClientSignals(cur map[int]any, client map[string]json.RawMessage) map[int]any {
	out := maps.Clone(cur)
	for k, raw := range client {
		id, err := strconv.Atoi(k)
		if err != nil {
			continue
		}
		if _, ok := cur[id]; !ok {
			continue
		}
		var v any
		if json.Unmarshal(raw, &v) == nil {
			out[id] = v
		}
	}
	return out
}

// push renders the view and sends the diff from the last render, then an
// err frame with failed when it is set, keeping both in the replay ring
// under one sequence number. Before the first attach there is no client to
// diff against: the new render replaces the dead render's state.
func (s *session) push(ref int, failed map[string]string) {
	next, err := s.render()
	if err != nil {
		panic(err)
	}
	defer s.updateMemory()
	if s.enc == nil {
		s.cur, s.stale = next, true
		return
	}
	d := s.enc.diff(&s.cur, &next)
	s.cur = next
	s.seq++
	f := s.withPushed(map[string]any{"t": "diff", "seq": s.seq, "d": d})
	if ref != 0 {
		f["ref"] = ref
	}
	if failed != nil {
		f["err"] = failed
	}
	b := mustJSON(f)
	s.remember(b)
	s.write(b)
	s.flushRedirect()
}

func (s *session) call(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("live: action panicked: %v", r)
		}
	}()
	return fn()
}

var errTooManyHandlers = errors.New("live: render bound more handler refs than WithMaxHandlers allows")

// render renders the whole view. A render over the handler cap is refused,
// so a runaway list cannot grow the session's handler table without bound.
func (s *session) render() (slot.Rendered, error) {
	t := slot.NewTrack(s.vctx)
	t.MarkAll()
	r := s.comp.RenderSlots(t)
	if m := s.h.maxHandlers; m > 0 && len(r.Handlers) > m {
		return slot.Rendered{}, errTooManyHandlers
	}
	return r, nil
}

func (s *session) remember(b json.RawMessage) {
	s.ring = append(s.ring, ringFrame{seq: s.seq, frame: b})
	s.ringSize += len(b)
	for len(s.ring) > 1 && (len(s.ring) > s.h.replay || s.ringSize > replayBytes) {
		s.ringSize -= len(s.ring[0].frame)
		s.ring = s.ring[1:]
	}
}

// write sends a frame if a socket is attached. A failed write drops the
// socket; its reader then reports the detach.
func (s *session) write(b []byte) {
	if s.conn == nil {
		return
	}
	if err := s.conn.write(s.ctx, s.seq, b); err != nil {
		s.conn.drop()
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
