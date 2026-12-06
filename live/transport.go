package live

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
)

// TransportMode selects how browsers attach to a session.
type TransportMode int

const (
	// TransportAuto serves WebSocket and SSE+POST. The runtime tries a
	// WebSocket first and falls back to SSE+POST when it cannot connect; a
	// page served over HTTP/2 or later starts with SSE+POST, which shares
	// the page's connection.
	TransportAuto TransportMode = iota
	// TransportWebSocket serves WebSocket only.
	TransportWebSocket
	// TransportSSE serves SSE+POST only: the client POSTs its join and
	// reads the reply as text/event-stream, then POSTs its events.
	TransportSSE
)

// WithTransport sets the transports the handler serves. Default TransportAuto.
func WithTransport(m TransportMode) Option { return func(h *Handler) { h.transport = m } }

// transport is one client connection as the session goroutine sees it.
type transport interface {
	// write sends one frame; seq is the session's sequence number after it.
	write(ctx context.Context, seq int, b []byte) error
	// close ends the connection after the frames already written.
	close(code websocket.StatusCode, reason string)
	// drop ends the connection at once.
	drop()
}

// wsReadLimit is the largest client message, in bytes. Client frames are
// small JSON events; the limit bounds what one message can make the server
// buffer and decode.
const wsReadLimit = 32 << 10

// acceptSocket upgrades r: the Origin must be r's own host or match one of
// origins, and permessage-deflate is off.
func acceptSocket(w http.ResponseWriter, r *http.Request, origins []string) (*websocket.Conn, error) {
	return accept(w, r, &websocket.AcceptOptions{OriginPatterns: origins, CompressionMode: websocket.CompressionDisabled})
}

var errOrigin = errors.New("live: origin not allowed")

// acceptSocket upgrades r for h. With WithOriginCheck, h checks the Origin
// itself, so WebSocket, SSE, and POST share one rule, and the websocket
// library's own check is skipped.
func (h *Handler) acceptSocket(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	if originTrusted(r) {
		return accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
	}
	if h.originFn == nil {
		return acceptSocket(w, r, h.origins)
	}
	if !h.originOK(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return nil, errOrigin
	}
	return accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true, CompressionMode: websocket.CompressionDisabled})
}

func accept(w http.ResponseWriter, r *http.Request, opts *websocket.AcceptOptions) (*websocket.Conn, error) {
	c, err := websocket.Accept(w, r, opts)
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(wsReadLimit)
	return c, nil
}

// readMessage reads one message. A text message that is not valid UTF-8
// fails the connection with 1007, as RFC 6455 section 8.1 requires; the
// websocket library leaves that check to the application.
func readMessage(ctx context.Context, c *websocket.Conn) (websocket.MessageType, []byte, error) {
	typ, b, err := c.Read(ctx)
	if err == nil && typ == websocket.MessageText && !utf8.Valid(b) {
		c.Close(websocket.StatusInvalidFramePayloadData, "invalid UTF-8")
		return typ, nil, errInvalidUTF8
	}
	return typ, b, err
}

var errInvalidUTF8 = errors.New("live: text message is not valid UTF-8")

type wsConn struct{ c *websocket.Conn }

func (w *wsConn) write(ctx context.Context, _ int, b []byte) error { return writeRaw(ctx, w.c, b) }
func (w *wsConn) close(code websocket.StatusCode, reason string)   { w.c.Close(code, reason) }
func (w *wsConn) drop()                                            { _ = w.c.CloseNow() }

// sseFrame is one frame queued for an SSE stream.
type sseFrame struct {
	seq int
	b   []byte
}

// sseConn is an SSE stream plus the POSTs that carry its client's events.
// The session goroutine queues frames on out; the GET handler that owns
// the stream writes them.
type sseConn struct {
	id   string
	bind string
	s    *session
	out  chan sseFrame
	done chan struct{}
	once sync.Once
}

func newSSEConn(bind string) *sseConn {
	id := make([]byte, 16)
	rand.Read(id)
	return &sseConn{
		id:   base64.RawURLEncoding.EncodeToString(id),
		bind: bind,
		out:  make(chan sseFrame, 64),
		done: make(chan struct{}),
	}
}

var errStreamClosed = errors.New("live: stream closed")

func (c *sseConn) write(ctx context.Context, seq int, b []byte) error {
	t := time.NewTimer(5 * time.Second)
	defer t.Stop()
	select {
	case c.out <- sseFrame{seq, b}:
		return nil
	case <-c.done:
		return errStreamClosed
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return errStreamClosed
	}
}

func (c *sseConn) close(websocket.StatusCode, string) { c.drop() }

func (c *sseConn) drop() { c.once.Do(func() { close(c.done) }) }

// joinError is why a join got no session.
type joinError struct {
	code, msg, reason string
	status            websocket.StatusCode
	// http is the HTTP status of a status error, else 0.
	http int
}

// joinSession finds the session a join names, or remounts one with the
// join's recovery state.
func (h *Handler) joinSession(r *http.Request, j clientMsg) (s *session, remount bool, jerr *joinError) {
	s, rejected := h.lookup(j.Sid, r)
	if rejected {
		return nil, false, &joinError{code: "W6007", msg: "session belongs to another auth session", reason: "session binding mismatch", status: websocket.StatusPolicyViolation}
	}
	if s != nil {
		return s, false, nil
	}
	rec := &Recovery{URL: j.URL, fp: j.FP, signals: j.Sig, form: formValues(j.Form)}
	s, _, err := h.mount(r, rec)
	switch {
	case errors.Is(err, errFull):
		return nil, false, &joinError{code: "W6001", msg: "session limit reached", reason: "session limit reached", status: websocket.StatusTryAgainLater}
	case err != nil:
		if code, text, ok := statusOf(err); ok {
			ws := websocket.StatusPolicyViolation
			if code >= 500 {
				ws = websocket.StatusInternalError
			}
			return nil, false, &joinError{code: "W0" + strconv.Itoa(code), msg: text, reason: text, status: ws, http: code}
		}
		return nil, false, &joinError{code: "W6003", msg: "mount failed", reason: "mount failed", status: websocket.StatusInternalError}
	}
	return s, true, nil
}

// originOK applies the WebSocket origin rule to SSE and POST requests: no
// Origin header, the request's own host, a WithOriginPatterns match, or,
// last, WithOriginCheck.
func (h *Handler) originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" || originTrusted(r) {
		return true
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	if h.originFn != nil && u.Host == "" {
		return false
	}
	if strings.EqualFold(u.Host, r.Host) {
		return true
	}
	for _, p := range h.origins {
		if ok, _ := path.Match(strings.ToLower(p), strings.ToLower(u.Host)); ok {
			return true
		}
	}
	return h.originFn != nil && h.originFn(r, u)
}

func isEventStream(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/event-stream")
}

// joinRequest is r as the session sees it on attach: the page's GET with
// no body, as for a WebSocket join, since the join frame was the body.
func joinRequest(r *http.Request) *http.Request {
	r2 := r.Clone(r.Context())
	r2.Method = http.MethodGet
	r2.Body = http.NoBody
	r2.ContentLength = 0
	r2.Header.Del("Content-Type")
	r2.Header.Del("Content-Length")
	return r2
}

func writeSSE(w io.Writer, seq int, b []byte) error {
	var head string
	if seq > 0 {
		head = "id: " + strconv.Itoa(seq) + "\n"
	}
	_, err := io.WriteString(w, head+"data: "+string(b)+"\n\n")
	return err
}

// serveSSE attaches an SSE stream to the session named by the join frame
// in the POST body; the signed sid and recovery state never go in the URL.
// A Last-Event-ID header overrides the join's last sequence number.
func (h *Handler) serveSSE(w http.ResponseWriter, r *http.Request) {
	if !h.originOK(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var j clientMsg
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&j) != nil || j.T != "join" {
		http.Error(w, "expected join", http.StatusBadRequest)
		return
	}
	if !protocolOK(j.V) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusConflict)
		_ = writeSSE(w, 0, errFrame(0, map[string]string{"code": CodeProtocol, "msg": protocolMsg(j.V)}))
		return
	}
	if j.Probe {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-store")
		_ = writeSSE(w, 0, h.probeFrame())
		return
	}
	if h.shuttingDown() {
		http.Error(w, "server shutting down", http.StatusServiceUnavailable)
		return
	}
	if last, err := strconv.Atoi(r.Header.Get("Last-Event-ID")); err == nil {
		j.Last = &last
	}
	r = joinRequest(r)
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")

	s, remount, jerr := h.joinSession(r, j)
	if jerr != nil {
		if jerr.http != 0 {
			w.WriteHeader(jerr.http)
		} else {
			w.WriteHeader(http.StatusOK)
		}
		_ = writeSSE(w, 0, errFrame(0, map[string]string{"code": jerr.code, "msg": jerr.msg}))
		rc.Flush()
		return
	}
	w.WriteHeader(http.StatusOK)
	ctx := r.Context()
	c := newSSEConn(h.bindingKey(r))
	c.s = s
	h.mu.Lock()
	h.streams[c.id] = c
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.streams, c.id)
		h.mu.Unlock()
	}()
	// The attach is queued before the client learns the stream id, so its
	// first POST reaches the session after the attach.
	if !s.post(ctx, attachMsg{conn: c, req: r, join: j, remount: remount}) {
		return
	}
	defer s.post(context.Background(), detachMsg{conn: c})
	if writeSSE(w, 0, mustJSON(map[string]any{"t": "open", "c": c.id})) != nil || rc.Flush() != nil {
		c.drop()
		return
	}
	beat := time.NewTicker(25 * time.Second)
	defer beat.Stop()
	for {
		select {
		case f := <-c.out:
			if writeSSE(w, f.seq, f.b) != nil || rc.Flush() != nil {
				c.drop()
				return
			}
		case <-c.done:
			for {
				select {
				case f := <-c.out:
					_ = writeSSE(w, f.seq, f.b)
				default:
					rc.Flush()
					return
				}
			}
		case <-ctx.Done():
			c.drop()
			return
		case <-beat.C:
			if _, err := io.WriteString(w, ": ping\n\n"); err != nil || rc.Flush() != nil {
				c.drop()
				return
			}
		}
	}
}

// servePost hands an SSE client's event to its session. The frame names
// its stream in "c"; the stream is the session's connection, as a socket
// is for WebSocket clients.
func (h *Handler) servePost(w http.ResponseWriter, r *http.Request) {
	if !h.originOK(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
		return
	}
	var m clientMsg
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&m) != nil || m.T != "evt" && m.T != "push" {
		http.Error(w, "expected evt", http.StatusBadRequest)
		return
	}
	h.mu.Lock()
	c := h.streams[m.C]
	h.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if c == nil {
		w.WriteHeader(http.StatusGone)
		_, _ = w.Write(errFrame(m.Ref, map[string]string{"code": "W6011", "msg": "stream closed"}))
		return
	}
	if h.bound() && h.bindingKey(r) != c.bind {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write(errFrame(m.Ref, map[string]string{"code": "W6007", "msg": "session belongs to another auth session"}))
		return
	}
	if !c.s.offer(m.event(c)) {
		b := errFrame(m.Ref, map[string]string{"code": "W6002", "msg": "session mailbox is full"})
		_ = c.write(r.Context(), 0, b)
		c.drop()
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write(b)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}
