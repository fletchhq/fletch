// Package live drives Crest views over a WebSocket. A page is rendered once
// on the server (the dead render), then the browser attaches to the same
// session and receives targeted diffs after each event.
//
// Live depends only on crest/slot: any type with a RenderSlots method can
// be a Live view.
package live

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"html"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/live/client"
)

// Local is a client-owned signal.
type Local[T any] = slot.Local[T]

// Shared is a signal that both the client and the server may set.
type Shared[T any] = slot.Shared[T]

// Component is a Live view: a Crest view with a Mount step. Mount runs
// exactly once per session, during the dead render or a remount.
// Actions are methods that take a context.Context; at run time that
// context is the session's *Ctx.
type Component interface {
	slot.Renderer
	Mount(*Ctx) error
}

// Ctx is the context a view is mounted and acted on with. It is cancelled
// when the session is evicted.
type Ctx struct {
	context.Context
	req *http.Request
}

// Request is the HTTP request that created or last attached the session.
func (c *Ctx) Request() *http.Request { return c.req }

// Handler serves one Live page. A plain GET gets the dead render; a
// WebSocket upgrade on the same URL attaches to a session. Mount it on any
// http.ServeMux, and mount client.Handler() at client.Path().
type Handler struct {
	newView    func() Component
	secret     []byte
	binding    func(*http.Request) string
	origins    []string
	pendingTTL time.Duration
	grace      time.Duration
	mailbox    int
	replay     int
	runtimeURL string
	layout     func(w io.Writer, r *http.Request, root []byte) error

	mu       sync.Mutex
	sessions map[string]*session
}

// Option configures a Handler.
type Option func(*Handler)

// WithSecret sets the HMAC key that signs session ids. Without it a random
// per-process key is used, so sessions do not survive a restart (clients
// then remount).
func WithSecret(key []byte) Option { return func(h *Handler) { h.secret = key } }

// WithSessionBinding ties each session id to the caller's auth session.
// fn returns the auth session key of a request (for example the value of a
// session cookie). The dead render signs the sid together with fn(r), and a
// join is rejected when fn of the WebSocket request does not match, so a
// leaked sid cannot be attached by another user.
func WithSessionBinding(fn func(*http.Request) string) Option {
	return func(h *Handler) { h.binding = fn }
}

// WithOriginPatterns allows WebSocket upgrades from these origin host
// patterns in addition to the request's own host.
func WithOriginPatterns(patterns ...string) Option {
	return func(h *Handler) { h.origins = append(h.origins, patterns...) }
}

// WithPendingTTL sets how long a dead render waits for its socket. Default 15s.
func WithPendingTTL(d time.Duration) Option { return func(h *Handler) { h.pendingTTL = d } }

// WithGrace sets how long a detached session is kept for resume. Default 30s.
func WithGrace(d time.Duration) Option { return func(h *Handler) { h.grace = d } }

// WithMailbox sets the per-session event queue size. Default 256.
func WithMailbox(n int) Option { return func(h *Handler) { h.mailbox = n } }

// WithReplay sets how many frames the replay ring keeps. Default 64.
func WithReplay(frames int) Option { return func(h *Handler) { h.replay = frames } }

// WithRuntimeURL sets the script URL the dead render loads. Default client.Path().
func WithRuntimeURL(url string) Option { return func(h *Handler) { h.runtimeURL = url } }

// WithLayout wraps the dead render in a page. root is the live root element
// followed by the runtime script tag. The default writes a minimal HTML
// document.
func WithLayout(fn func(w io.Writer, r *http.Request, root []byte) error) Option {
	return func(h *Handler) { h.layout = fn }
}

// New returns a Handler that builds a fresh view per session.
func New(newView func() Component, opts ...Option) *Handler {
	h := &Handler{
		newView:    newView,
		pendingTTL: 15 * time.Second,
		grace:      30 * time.Second,
		mailbox:    256,
		replay:     64,
		runtimeURL: client.Path(),
		sessions:   map[string]*session{},
	}
	for _, o := range opts {
		o(h)
	}
	if h.secret == nil {
		h.secret = make([]byte, 32)
		rand.Read(h.secret)
	}
	if h.layout == nil {
		h.layout = defaultLayout
	}
	return h
}

func defaultLayout(w io.Writer, _ *http.Request, root []byte) error {
	_, err := io.WriteString(w, "<!doctype html><html><head><meta charset=\"utf-8\"></head><body>"+string(root)+"</body></html>")
	return err
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		h.serveSocket(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s, out, err := h.mount(r)
	if err != nil {
		http.Error(w, "mount failed", http.StatusInternalServerError)
		return
	}
	var body bytes.Buffer
	sig, _ := json.Marshal(signalPatch(nil, out.Signals))
	body.WriteString(`<div data-f-live data-f-sid="` + h.sign(s.id, h.bindingKey(r)) + `" data-f-fp="` + out.Fingerprint + `" data-f-sig="` + html.EscapeString(string(sig)) + `">`)
	slot.WriteHTML(&body, &out)
	body.WriteString(`</div><script type="module" src="` + html.EscapeString(h.runtimeURL) + `"></script>`)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	h.layout(w, r, body.Bytes())
}

// mount creates a session, runs Mount once, renders it, and starts its
// goroutine in the pending state. It returns the first render, since the
// session's goroutine owns s.cur from then on.
func (h *Handler) mount(r *http.Request) (*session, slot.Rendered, error) {
	s := newSession(h, r)
	if err := s.comp.Mount(s.vctx); err != nil {
		s.cancel()
		return nil, slot.Rendered{}, err
	}
	s.cur = s.render()
	out := s.cur
	h.mu.Lock()
	h.sessions[s.id] = s
	h.mu.Unlock()
	go s.run()
	return s, out, nil
}

// lookup finds the session a join names. With a session binding, a sid
// that names a live session but does not verify for r's auth session is
// rejected rather than remounted.
func (h *Handler) lookup(sid string, r *http.Request) (s *session, rejected bool) {
	id, ok := h.verify(sid, h.bindingKey(r))
	h.mu.Lock()
	defer h.mu.Unlock()
	if !ok {
		return nil, h.binding != nil && h.sessions[id] != nil
	}
	return h.sessions[id], false
}

func (h *Handler) bindingKey(r *http.Request) string {
	if h.binding == nil {
		return ""
	}
	return h.binding(r)
}

func (h *Handler) evict(s *session) {
	h.mu.Lock()
	if h.sessions[s.id] == s {
		delete(h.sessions, s.id)
	}
	h.mu.Unlock()
	s.cancel()
}

// clientMsg is any client-to-server frame.
type clientMsg struct {
	T    string         `json:"t"`
	Sid  string         `json:"sid,omitempty"`
	FP   string         `json:"fp,omitempty"`
	Last *int           `json:"last,omitempty"`
	URL  string         `json:"url,omitempty"`
	Ref  int            `json:"ref,omitempty"`
	H    string         `json:"h,omitempty"`
	Sig  map[string]any `json:"sig,omitempty"`
}

func (h *Handler) serveSocket(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: h.origins})
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx := r.Context()

	joinCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	var j clientMsg
	_, data, err := c.Read(joinCtx)
	cancel()
	if err != nil || json.Unmarshal(data, &j) != nil || j.T != "join" {
		c.Close(websocket.StatusPolicyViolation, "expected join")
		return
	}

	s, rejected := h.lookup(j.Sid, r)
	if rejected {
		writeErr(ctx, c, 0, "W6007", "session belongs to another auth session")
		c.Close(websocket.StatusPolicyViolation, "session binding mismatch")
		return
	}
	remount := false
	if s == nil {
		if s, _, err = h.mount(r); err != nil {
			writeErr(ctx, c, 0, "W6003", "mount failed")
			c.Close(websocket.StatusInternalError, "mount failed")
			return
		}
		remount = true
	}
	if !s.post(ctx, attachMsg{conn: c, req: r, join: j, remount: remount}) {
		c.Close(websocket.StatusGoingAway, "session closed")
		return
	}

	for {
		_, data, err := c.Read(ctx)
		if err != nil {
			s.post(context.Background(), detachMsg{conn: c})
			return
		}
		var m clientMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "ping":
			writeFrame(ctx, c, map[string]any{"t": "pong"})
		case "evt":
			if !s.offer(evtMsg{conn: c, ref: m.Ref, h: m.H}) {
				writeErr(ctx, c, m.Ref, "W6002", "session mailbox is full")
				c.Close(websocket.StatusTryAgainLater, "mailbox full")
				s.post(context.Background(), detachMsg{conn: c})
				return
			}
		}
	}
}

func writeFrame(ctx context.Context, c *websocket.Conn, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return writeRaw(ctx, c, b)
}

func writeRaw(ctx context.Context, c *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}

func writeErr(ctx context.Context, c *websocket.Conn, ref int, code, msg string) error {
	f := map[string]any{"t": "err", "d": map[string]string{"code": code, "msg": msg}}
	if ref != 0 {
		f["ref"] = ref
	}
	return writeFrame(ctx, c, f)
}
