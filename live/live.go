// Package live drives Crest views over a WebSocket. A page is rendered once
// on the server (the dead render), then the browser attaches to the same
// session and receives targeted diffs after each event.
//
// Live depends only on crest/slot: any type with a RenderSlots method can
// be a Live view.
package live

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fletch.page/crest/slot"
	"fletch.page/live/client"
	"github.com/coder/websocket"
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
	req  *http.Request
	s    *session
	form url.Values
	// span is the Observer's context while Mount or an action runs. Its
	// values (a trace span, say) override the session's; cancellation stays
	// the session's.
	span atomic.Pointer[spanCtx]
}

type spanCtx struct{ context.Context }

// Value looks key up in the Observer's context while one is active, and in
// the session's context otherwise. WithSessionContext also looks up keys
// missing from the Observer's context in the session's context.
func (c *Ctx) Value(key any) any {
	if sp := c.span.Load(); sp != nil {
		if v := sp.Value(key); v != nil || c.s.h.sessionContext == nil {
			return v
		}
	}
	return c.Context.Value(key)
}

// Request is the HTTP request that created or last attached the session.
func (c *Ctx) Request() *http.Request { return c.req }

// FormValues is the form submitted with the event being handled, or nil.
// Crest-generated form actions read it through slot.Form.
func (c *Ctx) FormValues() url.Values { return c.form }

// Recoverer is implemented by views that restore client state after a
// remount: the session was gone (restart, eviction, another node), so Mount
// ran again and Recover gets what the client still had. Only what Recover
// reads comes back, and it is client input: never trust it for server-only
// fields.
type Recoverer interface {
	Recover(c *Ctx, r Recovery) error
}

// Recovery is the client state a reconnecting client sent with its join.
type Recovery struct {
	// URL is the page URL the client was on.
	URL     string
	fp      string
	signals map[string]json.RawMessage
	form    url.Values
	refs    []any
}

// Signal decodes the client's value of a signal into ptr, which must point
// to a Local or Shared field of the view (Signal(&b.Draft)). It reports
// whether the client sent a value that decoded.
func (r Recovery) Signal(ptr any) bool {
	for id, ref := range r.refs {
		if ref != ptr {
			continue
		}
		raw, ok := r.signals[strconv.Itoa(id)]
		return ok && json.Unmarshal(raw, ptr) == nil
	}
	return false
}

// Form returns the value the client had in the form control named name.
func (r Recovery) Form(name string) string { return r.form.Get(name) }

// Subscribe delivers every message src publishes to fn on the session's
// goroutine, serialized with user events, and pushes one diff after each
// batch. pubsub.Topic[T] satisfies src structurally. The subscription is
// cancelled when the session ends. When messages arrive faster than the
// session handles them (more than the mailbox size queued), the session is
// evicted and the client remounts.
func Subscribe[T any](c *Ctx, src interface {
	Subscribe(context.Context, func(T)) (func(), error)
}, fn func(*Ctx, T) error) error {
	s := c.s
	if s == nil {
		return errors.New("live: Subscribe needs the *live.Ctx of a session")
	}
	cancel, err := src.Subscribe(s.ctx, func(v T) {
		s.deliver(func() error { return fn(s.vctx, v) })
	})
	if err != nil {
		return err
	}
	s.onClose(cancel)
	return nil
}

// Handler serves one Live page. A plain GET gets the dead render; a
// WebSocket upgrade, or an SSE GET (Accept: text/event-stream) with its
// events POSTed back, on the same URL attaches to a session. Mount it on
// any http.ServeMux, and mount client.Handler() at client.Path().
type Handler struct {
	newView    func() Component
	secret     []byte
	binding    func(*http.Request) string
	hostBound  bool
	origins    []string
	originFn   func(*http.Request, *url.URL) bool
	pendingTTL time.Duration
	grace      time.Duration
	mailbox    int
	replay     int
	runtimeURL string
	layout     func(w io.Writer, r *http.Request, root []byte) error
	transport  TransportMode
	observer   Observer
	now        func() time.Time
	requestID  func(*http.Request) string
	csrfToken  func(*http.Request) string
	nonce      func(*http.Request) string
	endpoint   string
	// signalNames reports whether a dead render writes data-f-signals.
	signalNames func(*http.Request) bool
	devErrors   bool
	build       string
	fpOnce      sync.Once
	fp          string

	sessionContext func(context.Context, *http.Request) (context.Context, error)

	eventLimit int
	eventPer   time.Duration
	authorizer EventAuthorizer

	maxSessions int
	maxDetached int
	maxHandlers int

	mu       sync.Mutex
	sessions map[string]*session
	// detached holds detached sessions, least recently detached first.
	detached *list.List
	// streams holds the open SSE streams by id.
	streams   map[string]*sseConn
	memBytes  int64
	evictions int64
	// closing is set by Shutdown; joins are refused from then on.
	closing bool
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

// WithSessionContext extracts values once per mount or remount, never on
// resume, shell renders or probes. Add only immutable values to the clean
// base using dedicated keys: Observer values take precedence. Do not return
// the request context; all its values would live until the session ends.
// The session owns cancellation and ignores the returned context's deadline.
// A nil extractor panics. An error or nil context fails the mount.
//
// Extraction is not authorization. Bind sessions to their host and auth
// generation with WithHostBinding and WithSessionBinding, and recheck
// access with WithEventAuthorizer.
func WithSessionContext(extract func(context.Context, *http.Request) (context.Context, error)) Option {
	if extract == nil {
		panic("live: WithSessionContext requires a non-nil extractor")
	}
	return func(h *Handler) { h.sessionContext = extract }
}

// WithOriginPatterns allows WebSocket upgrades from these origin host
// patterns in addition to the request's own host.
func WithOriginPatterns(patterns ...string) Option {
	return func(h *Handler) { h.origins = append(h.origins, patterns...) }
}

// WithOriginCheck allows a cross-origin WebSocket, SSE, or POST request when
// fn returns true for its parsed Origin. fn is consulted only after the
// request's own host and WithOriginPatterns fail to match, and never for an
// Origin that does not parse to a URL with a host. A request without an
// Origin header is allowed, as without this option.
func WithOriginCheck(fn func(r *http.Request, origin *url.URL) bool) Option {
	return func(h *Handler) { h.originFn = fn }
}

// WithHostBinding ties each session id to the normalized request host
// (lowercase, without port or trailing dot), composed with any
// WithSessionBinding key, so a sid minted on one host cannot be joined,
// resumed, or posted to on another. It applies to anonymous sessions too.
func WithHostBinding() Option { return func(h *Handler) { h.hostBound = true } }

// WithPendingTTL sets how long a dead render waits for its socket. Default 15s.
func WithPendingTTL(d time.Duration) Option { return func(h *Handler) { h.pendingTTL = d } }

// WithGrace sets how long a detached session is kept for resume. Default 30s.
func WithGrace(d time.Duration) Option { return func(h *Handler) { h.grace = d } }

// WithMailbox sets the per-session event queue size. Default 256.
func WithMailbox(n int) Option { return func(h *Handler) { h.mailbox = n } }

// WithReplay sets how many frames the replay ring keeps. Default 64.
func WithReplay(frames int) Option { return func(h *Handler) { h.replay = frames } }

// WithMaxSessions caps the sessions of this handler. When it is full, the
// least recently detached session is evicted to make room; with none
// detached, a new page is a dead render without a session and a join that
// needs a new session gets err W6001. Default 0, no cap.
func WithMaxSessions(n int) Option { return func(h *Handler) { h.maxSessions = n } }

// WithMaxDetached caps how many detached sessions wait for their client;
// over the cap the least recently detached is evicted. Default 0, no cap.
func WithMaxDetached(n int) Option { return func(h *Handler) { h.maxDetached = n } }

// WithMaxHandlers caps the handler refs one render may bind. A render over
// the cap fails: the dead render answers 500 and a live session is evicted
// with err W6012. Default 10000; n <= 0 removes the cap.
func WithMaxHandlers(n int) Option { return func(h *Handler) { h.maxHandlers = n } }

// WithRuntimeURL sets the script URL the dead render loads. Default client.Path().
func WithRuntimeURL(url string) Option { return func(h *Handler) { h.runtimeURL = url } }

// WithCSRFToken sets how the dead render finds the request's CSRF token.
// A non-empty token is written to the live root as data-f-csrf, and the
// runtime sends it as the X-CSRF-Token header on its SSE join and event
// POSTs, so CSRF middleware in front of the page accepts them. Without it,
// or when the page has no root token, the runtime reads
// <meta name="csrf-token">.
func WithCSRFToken(fn func(*http.Request) string) Option {
	return func(h *Handler) { h.csrfToken = fn }
}

// WithLayout wraps the dead render in a page. root is the live root element
// followed by the runtime script tag. The default writes a minimal HTML
// document.
func WithLayout(fn func(w io.Writer, r *http.Request, root []byte) error) Option {
	return func(h *Handler) { h.layout = fn }
}

// New returns a Handler that builds a fresh view per session.
func New(newView func() Component, opts ...Option) *Handler {
	h := &Handler{
		newView:     newView,
		pendingTTL:  15 * time.Second,
		grace:       30 * time.Second,
		mailbox:     256,
		replay:      64,
		runtimeURL:  client.Path(),
		maxHandlers: 10000,
		now:         time.Now,
		sessions:    map[string]*session{},
		detached:    list.New(),
		streams:     map[string]*sseConn{},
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

func defaultLayout(w io.Writer, r *http.Request, root []byte) error {
	_, err := io.WriteString(w, "<!doctype html><html><head><meta charset=\"utf-8\">"+string(Head(r))+"</head><body>"+string(root)+"</body></html>")
	return err
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sse := h.transport != TransportWebSocket
	switch {
	case strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		if h.transport == TransportSSE {
			http.Error(w, "websocket transport is disabled", http.StatusForbidden)
			return
		}
		h.serveSocket(w, r)
		return
	case sse && r.Method == http.MethodPost && isEventStream(r):
		h.serveSSE(w, r)
		return
	case sse && r.Method == http.MethodPost:
		h.servePost(w, r)
		return
	case r.Method != http.MethodGet && r.Method != http.MethodHead:
		allow := "GET, HEAD"
		if sse {
			allow += ", POST"
		}
		w.Header().Set("Allow", allow)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if sh, ok := shellFrom(r.Context()); ok {
		h.serveShell(w, r, sh)
		return
	}
	s, out, err := h.mount(r, nil)
	sid := ""
	switch {
	case err == nil:
		if s.redirect != "" {
			h.end(s, SessionExpire)
			http.Redirect(w, r, s.redirect, http.StatusSeeOther)
			return
		}
		sid = h.sign(s.id, h.bindingKey(r))
		if s.head != "" {
			r = r.WithContext(context.WithValue(r.Context(), headKey{}, s.head))
		}
	case !errors.Is(err, errFull):
		h.mountFailed(w, err)
		return
	}
	var body bytes.Buffer
	sig, _ := json.Marshal(signalPatch(nil, out.Signals))
	body.WriteString(`<div data-f-live data-f-sid="` + sid + `" data-f-fp="` + out.Fingerprint + `" data-f-sig="` + html.EscapeString(string(sig)) + `" data-f-proto="` + strconv.Itoa(Protocol) + `"`)
	if h.csrfToken != nil {
		if tok := h.csrfToken(r); tok != "" {
			body.WriteString(` data-f-csrf="` + html.EscapeString(tok) + `"`)
		}
	}
	if h.endpoint != "" {
		body.WriteString(` data-f-endpoint="` + html.EscapeString(h.endpoint) + `"`)
	}
	if s != nil && h.signalNames != nil && h.signalNames(r) {
		if n, ok := s.comp.(slot.SignalNamer); ok {
			ids := map[string]int{}
			for id, name := range n.CrestSignalNames() {
				ids[name] = id
			}
			names, _ := json.Marshal(ids)
			body.WriteString(` data-f-signals="` + html.EscapeString(string(names)) + `"`)
		}
	}
	switch {
	case h.transport == TransportWebSocket:
		body.WriteString(` data-f-transport="ws"`)
	case h.transport == TransportSSE || r.ProtoMajor >= 2:
		body.WriteString(` data-f-transport="sse"`)
	}
	body.WriteString(`>`)
	_ = slot.WriteHTML(&body, &out)
	nonce := ""
	if h.nonce != nil {
		nonce = h.nonce(r)
	}
	body.WriteString(`</div>` + scriptTag(h.runtimeURL, nonce))
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = h.layout(w, r, body.Bytes())
}

var errFull = errors.New("live: session limit reached")

// mountFailed answers a dead render whose Mount failed: the status of a
// status error, else 500.
func (h *Handler) mountFailed(w http.ResponseWriter, err error) {
	if code, text, ok := statusOf(err); ok {
		http.Error(w, text, code)
		return
	}
	if h.devErrors {
		w.Header().Set(DevErrorHeader, "mount")
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Error(w, "mount failed", http.StatusInternalServerError)
}

// logMountError logs a mount that failed with anything but a 4xx status
// error. The Observer, when there is one, sees the error too; this keeps an
// app without one from losing it.
func (h *Handler) logMountError(r *http.Request, view string, err error) {
	if code, _, ok := statusOf(err); ok && code < 500 {
		return
	}
	id := ""
	if h.requestID != nil {
		id = h.requestID(r)
	} else {
		id = r.Header.Get("X-Request-ID")
	}
	slog.Default().Error("live: mount failed", "view", view, "request_id", id,
		"method", r.Method, "path", r.URL.Path, "error", err)
}

// mount creates a session, runs Mount once, renders it, and starts its
// goroutine in the pending state. It returns the first render, since the
// session's goroutine owns s.cur from then on. When the handler is full it
// still renders, and returns errFull with no session.
//
// With rec, Recover runs only when the client's fingerprint matches the
// render: signal ids of another template may name other fields, so a
// client on another template gets a full render marked stale instead.
func (h *Handler) mount(r *http.Request, rec *Recovery) (*session, slot.Rendered, error) {
	base := context.Background()
	if h.sessionContext != nil {
		values, err := h.sessionContext(base, r)
		if err == nil && values == nil {
			err = errors.New("live: session context extractor returned nil")
		}
		if err != nil {
			h.logMountError(r, "", err)
			return nil, slot.Rendered{}, err
		}
		base = context.WithoutCancel(values)
	}
	s := newSessionWithContext(base, h, r)
	registered := h.register(s)
	started := false
	defer func() {
		if !started {
			h.end(s, "")
		}
	}()
	err := s.observe(h.startMount(r.Context(), s.view), func() error {
		if err := s.comp.Mount(s.vctx); err != nil {
			return err
		}
		rv, ok := s.comp.(Recoverer)
		if !ok || rec == nil {
			return nil
		}
		mounted, err := s.render()
		if err != nil || mounted.Fingerprint != rec.fp {
			return err
		}
		if src, ok := s.comp.(slot.SignalSource); ok {
			rec.refs = src.CrestSignals()
		}
		s.recoverErr = rv.Recover(s.vctx, *rec)
		return nil
	})
	if err != nil {
		h.logMountError(r, s.view, err)
		return nil, slot.Rendered{}, err
	}
	first, err := s.render()
	if err != nil {
		h.logMountError(r, s.view, err)
		return nil, slot.Rendered{}, err
	}
	s.cur = first
	s.staleMount = rec != nil && rec.fp != "" && rec.fp != first.Fingerprint
	if hp, ok := s.comp.(HeadProvider); ok {
		s.head = hp.Head()
	}
	if !registered {
		return nil, first, errFull
	}
	started = true
	h.changed(s, SessionOpen, 1, 0)
	s.updateMemory()
	go s.run()
	return s, first, nil
}

// register adds s, first evicting the least recently detached session when
// the handler is at its cap. It reports false when there is no room.
func (h *Handler) register(s *session) bool {
	h.mu.Lock()
	var victim *session
	var gone removal
	if h.maxSessions > 0 && len(h.sessions) >= h.maxSessions {
		front := h.detached.Front()
		if front == nil {
			h.mu.Unlock()
			return false
		}
		victim = front.Value.(*session)
		gone = h.removeLocked(victim)
	}
	h.sessions[s.id] = s
	h.mu.Unlock()
	if victim != nil {
		h.evicted(victim, gone)
	}
	return true
}

// detach records that s lost its socket, evicting the least recently
// detached session when there are more than maxDetached.
func (h *Handler) detach(s *session) {
	h.mu.Lock()
	var victim *session
	var gone removal
	detached := false
	if h.sessions[s.id] == s && s.elem == nil {
		detached = true
		s.elem = h.detached.PushBack(s)
		if h.maxDetached > 0 && h.detached.Len() > h.maxDetached {
			victim = h.detached.Front().Value.(*session)
			gone = h.removeLocked(victim)
		}
	}
	h.mu.Unlock()
	if detached {
		h.changed(s, SessionDetach, -1, 1)
	}
	if victim != nil {
		h.evicted(victim, gone)
	}
}

// attach records that s has a socket again, from a request whose binding
// key is bind.
func (h *Handler) attach(s *session, bind string) {
	h.mu.Lock()
	s.bind = bind
	resumed := s.elem != nil
	if resumed {
		h.detached.Remove(s.elem)
		s.elem = nil
	}
	h.mu.Unlock()
	if resumed {
		h.changed(s, SessionAttach, 1, -1)
	} else {
		h.changed(s, SessionAttach, 0, 0)
	}
}

func (h *Handler) removeLocked(s *session) (r removal) {
	if h.sessions[s.id] == s {
		r = removal{live: true, detached: s.elem != nil, mem: s.mem}
		delete(h.sessions, s.id)
		h.memBytes -= s.mem
		s.mem = 0
	}
	if s.elem != nil {
		h.detached.Remove(s.elem)
		s.elem = nil
	}
	return r
}

// lookup finds the session a join names. With a session binding, a sid
// that names a live session but does not verify for r's auth session is
// rejected rather than remounted.
func (h *Handler) lookup(sid string, r *http.Request) (s *session, rejected bool) {
	id, ok := h.verify(sid, h.bindingKey(r))
	h.mu.Lock()
	defer h.mu.Unlock()
	if !ok {
		return nil, h.bound() && h.sessions[id] != nil
	}
	return h.sessions[id], false
}

func (h *Handler) bound() bool { return h.binding != nil || h.hostBound }

// authKey is r's WithSessionBinding key, the key EvictBinding matches.
func (h *Handler) authKey(r *http.Request) string {
	if h.binding == nil {
		return ""
	}
	return h.binding(r)
}

// bindingKey is the key a sid is signed with: authKey, prefixed with r's
// host under WithHostBinding.
func (h *Handler) bindingKey(r *http.Request) string {
	if !h.hostBound {
		return h.authKey(r)
	}
	key := "host:" + normHost(r.Host)
	if h.binding != nil {
		key += "|" + h.binding(r)
	}
	return key
}

// normHost lowercases host and drops its port, IPv6 brackets, and a single
// trailing dot.
func normHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// end removes s and closes it. change is reported to the Observer: a
// SessionExpire or SessionEvict, or "" for a session that never opened.
func (h *Handler) end(s *session, change string) {
	h.mu.Lock()
	gone := h.removeLocked(s)
	if gone.live && change == SessionEvict {
		h.evictions++
	}
	h.mu.Unlock()
	s.close()
	h.removed(s, change, gone)
}

// evicted closes a session that was already removed to make room.
func (h *Handler) evicted(s *session, gone removal) {
	h.mu.Lock()
	h.evictions++
	h.mu.Unlock()
	s.close()
	h.removed(s, SessionEvict, gone)
}

// clientMsg is any client-to-server frame.
type clientMsg struct {
	T     string                     `json:"t"`
	Sid   string                     `json:"sid,omitempty"`
	FP    string                     `json:"fp,omitempty"`
	Last  *int                       `json:"last,omitempty"`
	URL   string                     `json:"url,omitempty"`
	Ref   int                        `json:"ref,omitempty"`
	C     string                     `json:"c,omitempty"`
	H     string                     `json:"h,omitempty"`
	Sig   map[string]json.RawMessage `json:"sig,omitempty"`
	State map[string]json.RawMessage `json:"state,omitempty"`
	Form  map[string]json.RawMessage `json:"form,omitempty"`
	// N and P are the name and payload of a hook's pushEvent ("push").
	N string          `json:"n,omitempty"`
	P json.RawMessage `json:"p,omitempty"`
	// V is the client's Protocol; Probe asks for a probe frame instead of
	// a session.
	V     int  `json:"v,omitempty"`
	Probe bool `json:"probe,omitempty"`
}

// event is the evtMsg of an "evt" or "push" frame from conn.
func (m clientMsg) event(conn transport) evtMsg {
	e := evtMsg{conn: conn, ref: m.Ref, h: m.H, form: formValues(m.Form), sig: m.Sig, state: m.State}
	if m.T == "push" {
		e.h, e.isPush, e.push, e.payload = "", true, m.N, m.P
	}
	return e
}

// formValues converts a frame's form, whose values are strings or string
// arrays, to url.Values.
func formValues(f map[string]json.RawMessage) url.Values {
	if f == nil {
		return nil
	}
	out := make(url.Values, len(f))
	for k, raw := range f {
		var one string
		if json.Unmarshal(raw, &one) == nil {
			out[k] = []string{one}
			continue
		}
		var many []string
		if json.Unmarshal(raw, &many) == nil {
			out[k] = many
		}
	}
	return out
}

func (h *Handler) serveSocket(w http.ResponseWriter, r *http.Request) {
	c, err := h.acceptSocket(w, r)
	if err != nil {
		return
	}
	defer c.CloseNow()
	ctx := r.Context()

	joinCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	var j clientMsg
	_, data, err := readMessage(joinCtx, c)
	cancel()
	if err != nil || json.Unmarshal(data, &j) != nil || j.T != "join" {
		c.Close(websocket.StatusPolicyViolation, "expected join")
		return
	}

	wc := &wsConn{c}
	if !protocolOK(j.V) {
		_ = writeErr(ctx, wc, 0, CodeProtocol, protocolMsg(j.V))
		c.Close(websocket.StatusPolicyViolation, "protocol mismatch")
		return
	}
	if j.Probe {
		_ = writeRaw(ctx, c, h.probeFrame())
		c.Close(websocket.StatusNormalClosure, "probe")
		return
	}
	if h.shuttingDown() {
		c.Close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	s, remount, jerr := h.joinSession(r, j)
	if jerr != nil {
		_ = writeErr(ctx, wc, 0, jerr.code, jerr.msg)
		c.Close(jerr.status, jerr.reason)
		return
	}
	if !s.post(ctx, attachMsg{conn: wc, req: r, join: j, remount: remount}) {
		c.Close(websocket.StatusGoingAway, "session closed")
		return
	}

	for {
		_, data, err := readMessage(ctx, c)
		if err != nil {
			s.post(context.Background(), detachMsg{conn: wc})
			return
		}
		var m clientMsg
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "ping":
			_ = writeFrame(ctx, c, map[string]any{"t": "pong"})
		case "evt", "push":
			if !s.offer(m.event(wc)) {
				_ = writeErr(ctx, wc, m.Ref, "W6002", "session mailbox is full")
				c.Close(websocket.StatusTryAgainLater, "mailbox full")
				s.post(context.Background(), detachMsg{conn: wc})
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

func writeErr(ctx context.Context, c transport, ref int, code, msg string) error {
	return c.write(ctx, 0, errFrame(ref, map[string]string{"code": code, "msg": msg}))
}

func errFrame(ref int, d map[string]string) []byte {
	f := map[string]any{"t": "err", "d": d}
	if ref != 0 {
		f["ref"] = ref
	}
	return mustJSON(f)
}
