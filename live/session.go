package live

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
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

	cur      slot.Rendered
	conn     *websocket.Conn
	attached bool
	enc      *encoder
	seq      int
	base     int
	ring     []ringFrame
	ringSize int
	timer    *time.Timer
}

type ringFrame struct {
	seq  int
	data json.RawMessage
}

type attachMsg struct {
	conn    *websocket.Conn
	req     *http.Request
	join    clientMsg
	remount bool
}

type detachMsg struct{ conn *websocket.Conn }

type evtMsg struct {
	conn *websocket.Conn
	ref  int
	h    string
}

func newSession(h *Handler, r *http.Request) *session {
	ctx, cancel := context.WithCancel(context.Background())
	id := make([]byte, 16)
	rand.Read(id)
	return &session{
		h:      h,
		id:     base64.RawURLEncoding.EncodeToString(id),
		comp:   h.newView(),
		vctx:   &Ctx{Context: ctx, req: r},
		ctx:    ctx,
		cancel: cancel,
		mail:   make(chan any, h.mailbox),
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
	if !ok {
		return "", false
	}
	return id, hmac.Equal([]byte(h.sign(id, bind)), []byte(sid))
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
				s.h.evict(s)
				return
			}
		case m := <-s.mail:
			if !s.handle(m) {
				return
			}
		}
	}
}

func (s *session) handle(m any) (alive bool) {
	defer func() {
		if r := recover(); r != nil {
			if s.conn != nil {
				writeErr(s.ctx, s.conn, 0, "W6006", "session crashed")
				s.conn.Close(websocket.StatusInternalError, "session crashed")
			}
			s.h.evict(s)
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
		}
	case evtMsg:
		if m.conn == s.conn {
			s.dispatch(m)
		}
	}
	return true
}

func (s *session) attach(m attachMsg) {
	if s.conn != nil && s.conn != m.conn {
		s.conn.Close(websocket.StatusPolicyViolation, "replaced by a newer connection")
	}
	s.conn = m.conn
	s.vctx.req = m.req
	s.timer.Stop()
	s.enc = newEncoder()
	j := m.join
	first := !s.attached
	s.attached = true
	switch {
	case m.remount:
		s.sendMount("remount")
	case first && j.FP == s.cur.Fingerprint:
		s.seq++
		s.base, s.ring, s.ringSize = s.seq, nil, 0
		s.write(mustJSON(map[string]any{"t": "mount", "seq": s.seq, "d": map[string]any{"fp": s.cur.Fingerprint}}))
	case !first && j.Last != nil && s.canReplay(*j.Last):
		frames := []json.RawMessage{}
		for _, f := range s.ring {
			if f.seq > *j.Last {
				frames = append(frames, f.data)
			}
		}
		s.write(mustJSON(map[string]any{"t": "resume", "rec": "replay", "seq": s.seq, "frames": frames}))
	default:
		s.sendMount("rerender")
	}
}

// canReplay reports whether the ring holds every frame after last.
func (s *session) canReplay(last int) bool {
	if last < s.base || last > s.seq {
		return false
	}
	return last == s.seq || len(s.ring) > 0 && s.ring[0].seq <= last+1
}

func (s *session) sendMount(rec string) {
	s.seq++
	s.base, s.ring, s.ringSize = s.seq, nil, 0
	d := s.enc.slots(&s.cur.Template, s.cur.Dynamic)
	d["fp"] = s.enc.tpl(&s.cur.Template)
	if sig := signalPatch(nil, s.cur.Signals); len(sig) > 0 {
		d["sig"] = sig
	}
	s.enc.flush(d)
	s.write(mustJSON(map[string]any{"t": "mount", "seq": s.seq, "rec": rec, "d": d}))
}

func (s *session) dispatch(m evtMsg) {
	h, ok := s.cur.Handlers[m.h]
	if !ok {
		writeErr(s.ctx, s.conn, m.ref, "W6004", "unknown handler "+m.h)
		return
	}
	actErr := s.call(h)
	next := s.render()
	d := s.enc.diff(&s.cur, &next)
	s.cur = next
	s.seq++
	f := mustJSON(map[string]any{"t": "diff", "seq": s.seq, "ref": m.ref, "d": d})
	s.remember(f)
	s.write(f)
	if actErr != nil {
		writeErr(s.ctx, s.conn, m.ref, "W6005", "action failed")
	}
}

func (s *session) call(h slot.Handler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("live: action panicked: %v", r)
		}
	}()
	return h(s.vctx)
}

func (s *session) render() slot.Rendered {
	t := slot.NewTrack(s.vctx)
	t.MarkAll()
	return s.comp.RenderSlots(t)
}

func (s *session) remember(data []byte) {
	s.ring = append(s.ring, ringFrame{seq: s.seq, data: data})
	s.ringSize += len(data)
	for len(s.ring) > 1 && (len(s.ring) > s.h.replay || s.ringSize > replayBytes) {
		s.ringSize -= len(s.ring[0].data)
		s.ring = s.ring[1:]
	}
}

// write sends a frame if a socket is attached. A failed write drops the
// socket; its reader then reports the detach.
func (s *session) write(b []byte) {
	if s.conn == nil {
		return
	}
	if err := writeRaw(s.ctx, s.conn, b); err != nil {
		s.conn.CloseNow()
	}
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
