// Package web serves an agent to browser frontends over server-sent
// events: the Vercel AI SDK UI message stream (useChat) by default, or the
// AG-UI protocol. Mount Handler under a prefix with http.StripPrefix:
//
//	r.Mount("/api/chat", http.StripPrefix("/api/chat", web.Handler(assistant, web.WithAuthorize(canApprove))))
//
// Routes, relative to the mount point:
//
//	POST /                                   start a turn and stream it
//	GET  /turns/{turn}/events                replay and follow a turn (Last-Event-ID)
//	POST /turns/{turn}/approvals/{call}      decide an approval; streams the resumed turn
//
// A turn runs to its end even when the client disconnects; the client
// reconnects to the events route with the last event ID it saw. That
// route needs an agent whose store is an EventLog or that publishes with
// agent.WithEvents. Errors are RFC 9457 problem details.
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"strconv"
	"sync"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/agent"
	"github.com/fletchhq/fletch/ai/stream/agui"
	"github.com/fletchhq/fletch/ai/stream/vercel"
	"github.com/fletchhq/fletch/router"
)

// Option configures Handler.
type Option func(*config)

type protocol int

const (
	protoVercel protocol = iota
	protoAGUI
)

type config struct {
	protocol  protocol
	authorize func(r *http.Request, ap *agent.Approval) error
	access    func(r *http.Request, threadID string) error
	shutdown  context.Context
}

// Vercel streams the Vercel AI SDK UI message stream, which useChat reads.
// It is the default.
var Vercel Option = func(c *config) { c.protocol = protoVercel }

// AGUI streams AG-UI events. A turn that waits for approval ends its run
// with an interrupt outcome; a request whose body carries a resume array
// decides those interrupts and streams the resumed turn.
var AGUI Option = func(c *config) { c.protocol = protoAGUI }

// WithAuthorize decides who may approve or reject a tool call. Without it
// every decision is refused with 403.
func WithAuthorize(fn func(r *http.Request, ap *agent.Approval) error) Option {
	return func(c *config) { c.authorize = fn }
}

// WithThreadAccess checks every request against the thread it reads or
// writes. Without it any caller that knows a thread or turn ID may use it,
// so set it, or mount the handler behind middleware that does, whenever
// threads belong to users.
func WithThreadAccess(fn func(r *http.Request, threadID string) error) Option {
	return func(c *config) { c.access = fn }
}

// WithShutdown ends open streams when ctx is done, such as the app's
// shutdown context, so the server can drain.
func WithShutdown(ctx context.Context) Option { return func(c *config) { c.shutdown = ctx } }

type handler struct {
	a   *agent.Agent
	cfg config
}

// Handler returns the HTTP handler for a.
func Handler(a *agent.Agent, opts ...Option) http.Handler {
	h := &handler{a: a}
	for _, o := range opts {
		o(&h.cfg)
	}
	r := router.New()
	router.PostText(r, "", "/", h.start)
	router.GetText(r, "", "/turns/{turn}/events", h.events)
	router.PostText(r, "", "/turns/{turn}/approvals/{call}", h.decide)
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		sw := &sealWriter{ResponseWriter: w}
		r.ServeHTTP(sw, req.WithContext(context.WithValue(req.Context(), sealKey{}, sw)))
	})
}

// sealWriter drops what is written after a handler has answered. The typed
// routes write their string result after the handler returns, which would
// follow a stream or a problem the handler already wrote.
type sealWriter struct {
	http.ResponseWriter
	mu     sync.Mutex
	sealed bool
}

type sealKey struct{}

func seal(c *router.Ctx) {
	if sw, ok := c.Context().Value(sealKey{}).(*sealWriter); ok {
		sw.mu.Lock()
		sw.sealed = true
		sw.mu.Unlock()
	}
}

func (w *sealWriter) isSealed() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sealed
}

func (w *sealWriter) WriteHeader(code int) {
	if !w.isSealed() {
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w *sealWriter) Write(b []byte) (int, error) {
	if w.isSealed() {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

func (w *sealWriter) Flush() { http.NewResponseController(w.ResponseWriter).Flush() }

func (w *sealWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// none is the input of routes that read their body themselves.
type none struct{}

func (*none) Bind(*router.Ctx) error          { return nil }
func (*none) Authorize(context.Context) error { return nil }

type turnIn struct {
	Turn string `path:"turn"`
}

func (in *turnIn) Bind(c *router.Ctx) error { in.Turn = c.Param("turn"); return nil }

// Authorize allows every caller: the handler checks thread access and
// approvals itself, against the stored turn.
func (*turnIn) Authorize(context.Context) error { return nil }

type decideIn struct {
	Turn string `path:"turn"`
	Call string `path:"call"`
}

func (in *decideIn) Bind(c *router.Ctx) error {
	in.Turn, in.Call = c.Param("turn"), c.Param("call")
	return nil
}

// Authorize allows every caller: the handler checks thread access and
// WithAuthorize against the stored approval.
func (*decideIn) Authorize(context.Context) error { return nil }

// problem answers err as problem details and seals the response.
func problem(c *router.Ctx, err error) (string, error) {
	status := http.StatusInternalServerError
	var p router.Problem
	switch {
	case errors.As(err, &p):
		status = p.Status
	case errors.Is(err, agent.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, agent.ErrPendingApprovals), errors.Is(err, agent.ErrConflict), errors.Is(err, agent.ErrAlreadyResolved), errors.Is(err, agent.ErrNotResumable):
		status = http.StatusConflict
	case errors.Is(err, agent.ErrNoStore), errors.Is(err, agent.ErrNoEvents):
		status = http.StatusNotImplemented
	}
	if p.Status == 0 {
		detail := err.Error()
		if status == http.StatusInternalServerError {
			detail = "internal server error"
		}
		p = router.NewProblem(status, detail)
	}
	_ = c.Problem(p)
	seal(c)
	return "", nil
}

func badRequest(detail string) error { return router.NewProblem(http.StatusBadRequest, detail) }

func forbidden(detail string) error { return router.NewProblem(http.StatusForbidden, detail) }

type startBody struct {
	ID       string          `json:"id"`
	ThreadID string          `json:"threadId"`
	Message  json.RawMessage `json:"message"`
	Messages []uiMessage     `json:"messages"`
	Resume   []resumeItem    `json:"resume"`
}

type uiMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
	Parts   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"parts"`
}

type resumeItem struct {
	InterruptID string `json:"interruptId"`
	Status      string `json:"status"`
	Payload     struct {
		Approved   bool            `json:"approved"`
		Reason     string          `json:"reason"`
		EditedArgs json.RawMessage `json:"editedArgs"`
	} `json:"payload"`
}

// text is the message text: a plain string, or the text parts or string
// content of a UI message.
func (m uiMessage) text() string {
	var s string
	if json.Unmarshal(m.Content, &s) == nil && s != "" {
		return s
	}
	for _, p := range m.Parts {
		if p.Type == "text" {
			s += p.Text
		}
	}
	return s
}

// input is the new user message: "message" as a string or a UI message,
// else the last user message of "messages".
func (b *startBody) input() string {
	if len(b.Message) > 0 {
		var s string
		if json.Unmarshal(b.Message, &s) == nil {
			return s
		}
		var m uiMessage
		if json.Unmarshal(b.Message, &m) == nil {
			return m.text()
		}
	}
	for i := len(b.Messages) - 1; i >= 0; i-- {
		if b.Messages[i].Role == "user" {
			return b.Messages[i].text()
		}
	}
	return ""
}

func (h *handler) checkThread(r *http.Request, threadID string) error {
	if h.cfg.access == nil {
		return nil
	}
	if err := h.cfg.access(r, threadID); err != nil {
		return forbidden(err.Error())
	}
	return nil
}

func (h *handler) start(c *router.Ctx, _ *none) (string, error) {
	var body startBody
	if err := c.DecodeJSON(&body); err != nil {
		return problem(c, badRequest("the body is not valid JSON: "+err.Error()))
	}
	thread := body.ThreadID
	if thread == "" {
		thread = body.ID
	}
	if err := h.checkThread(c.Request(), thread); err != nil {
		return problem(c, err)
	}
	if len(body.Resume) > 0 {
		turn, err := h.resolveInterrupts(c, thread, body.Resume)
		if err != nil {
			return problem(c, err)
		}
		return h.resumeStream(c, thread, turn)
	}
	text := body.input()
	if text == "" {
		return problem(c, badRequest("no user message: send \"message\", or \"messages\" ending in a user message"))
	}
	turn, err := h.a.Begin(c.Context(), thread, ai.User(text))
	if err != nil {
		return problem(c, err)
	}
	t, err := h.a.Store().Turn(c.Context(), turn)
	if err != nil {
		return problem(c, err)
	}
	return h.stream(c, t.ThreadID, turn, 0)
}

// resolveInterrupts decides AG-UI interrupts, which are tool call IDs of
// the thread's waiting turn, and returns that turn.
func (h *handler) resolveInterrupts(c *router.Ctx, thread string, items []resumeItem) (agent.TurnID, error) {
	store := h.a.Store()
	if store == nil {
		return "", agent.ErrNoStore
	}
	pending, err := store.PendingApprovals(c.Context(), thread)
	if err != nil {
		return "", err
	}
	var turn agent.TurnID
	for _, it := range items {
		var ap *agent.Approval
		for i := range pending {
			if pending[i].CallID == it.InterruptID {
				ap = &pending[i]
			}
		}
		if ap == nil {
			return "", badRequest("no open interrupt " + it.InterruptID + " on this thread")
		}
		d := agent.Reject("cancelled")
		if it.Status == "resolved" {
			d = agent.Reject(it.Payload.Reason)
			if it.Payload.Approved {
				d = agent.Approve()
				if len(it.Payload.EditedArgs) > 0 && string(bytes.TrimSpace(it.Payload.EditedArgs)) != "null" {
					d = agent.Edit(it.Payload.EditedArgs)
				}
			}
		}
		if err := h.resolve(c, ap, d); err != nil {
			return "", err
		}
		turn = ap.Turn
	}
	return turn, nil
}

func (h *handler) resolve(c *router.Ctx, ap *agent.Approval, d agent.Decision) error {
	if h.cfg.authorize == nil {
		return forbidden("approvals are not enabled: the handler has no web.WithAuthorize")
	}
	if err := h.cfg.authorize(c.Request(), ap); err != nil {
		return forbidden(err.Error())
	}
	_, err := h.a.Resolve(c.Context(), ap.ID, d)
	return err
}

func (h *handler) decide(c *router.Ctx, in *decideIn) (string, error) {
	store := h.a.Store()
	if store == nil {
		return problem(c, agent.ErrNoStore)
	}
	ap, err := store.Approval(c.Context(), agent.ApprovalID(agent.TurnID(in.Turn), in.Call))
	if err != nil {
		return problem(c, err)
	}
	if err := h.checkThread(c.Request(), ap.ThreadID); err != nil {
		return problem(c, err)
	}
	var body struct {
		Approved bool            `json:"approved"`
		Reason   string          `json:"reason"`
		Args     json.RawMessage `json:"args"`
	}
	if err := c.DecodeJSON(&body); err != nil {
		return problem(c, badRequest("the body is not valid JSON: "+err.Error()))
	}
	d := agent.Reject(body.Reason)
	if body.Approved {
		d = agent.Approve()
		if len(body.Args) > 0 && string(body.Args) != "null" {
			d = agent.Edit(body.Args)
		}
	}
	if err := h.resolve(c, ap, d); err != nil {
		return problem(c, err)
	}
	return h.resumeStream(c, ap.ThreadID, ap.Turn)
}

// resumeStream streams the resumed turn once every approval is decided,
// and answers 202 while some still wait.
func (h *handler) resumeStream(c *router.Ctx, thread string, turn agent.TurnID) (string, error) {
	ready, err := agent.Ready(c.Context(), h.a.Store(), turn)
	if err != nil {
		return problem(c, err)
	}
	if !ready {
		_ = c.JSON(http.StatusAccepted, map[string]string{"status": "pending", "turn": string(turn)})
		seal(c)
		return "", nil
	}
	var base int64
	if l := h.a.EventLog(); l != nil {
		for e, err := range l.Events(c.Context(), turn, 0) {
			if err != nil {
				return problem(c, err)
			}
			base = e.Seq
		}
	}
	return h.stream(c, thread, turn, base)
}

type numbered struct {
	seq int64
	e   ai.Event
	err error
}

// stream runs the turn detached from the request, so it finishes when the
// client goes away, and streams its events numbered from base+1.
func (h *handler) stream(c *router.Ctx, thread string, turn agent.TurnID, base int64) (string, error) {
	c.ResponseWriter().Header().Set("X-Fletch-Thread", thread)
	c.ResponseWriter().Header().Set("X-Fletch-Turn", string(turn))
	events := make(chan numbered, 64)
	reqCtx := c.Context()
	go func() {
		defer close(events)
		seq := base
		for e, err := range h.a.ResumeStream(context.WithoutCancel(reqCtx), turn) {
			seq++
			select {
			case events <- numbered{seq: seq, e: e, err: err}:
			case <-reqCtx.Done():
			}
		}
	}()
	seq := func(yield func(numbered) bool) {
		for n := range events {
			if !yield(n) {
				return
			}
		}
	}
	err := h.sse(c, thread, turn, seq)
	seal(c)
	return "", err
}

func (h *handler) events(c *router.Ctx, in *turnIn) (string, error) {
	store := h.a.Store()
	if store == nil {
		return problem(c, agent.ErrNoStore)
	}
	turn := agent.TurnID(in.Turn)
	t, err := store.Turn(c.Context(), turn)
	if err != nil {
		return problem(c, err)
	}
	if err := h.checkThread(c.Request(), t.ThreadID); err != nil {
		return problem(c, err)
	}
	after := int64(0)
	last := c.Request().Header.Get("Last-Event-ID")
	if last == "" {
		last, _ = c.Query("after")
	}
	if last != "" {
		if after, err = strconv.ParseInt(last, 10, 64); err != nil || after < 0 {
			return problem(c, badRequest("Last-Event-ID must be an event number"))
		}
	}
	next, stop := iter.Pull2(h.a.Follow(c.Context(), turn, after))
	defer stop()
	first, err, ok := next()
	if err != nil {
		return problem(c, err)
	}
	seq := func(yield func(numbered) bool) {
		for e, err := first, error(nil); ok; e, err, ok = next() {
			n := numbered{seq: e.Seq, e: e.Event, err: err}
			if err == nil && e.Event == nil {
				if e.Status != agent.StatusFailed && e.Status != agent.StatusStopped {
					return
				}
				n.err = errors.New(e.Error)
			}
			if !yield(n) || n.err != nil {
				return
			}
		}
	}
	err = h.sse(c, t.ThreadID, turn, seq)
	seal(c)
	return "", err
}

// sse encodes numbered events with the handler's protocol, giving each
// server-sent event the number of the turn event it came from.
func (h *handler) sse(c *router.Ctx, thread string, turn agent.TurnID, events iter.Seq[numbered]) error {
	var opts []router.SSEOption
	if h.cfg.shutdown != nil {
		opts = append(opts, router.SSEShutdown(h.cfg.shutdown))
	}
	return router.SSE(c, func(ctx context.Context, s *router.SSEStream) error {
		sink := &sseSink{s: s}
		seq := func(yield func(ai.Event, error) bool) {
			for n := range events {
				if ctx.Err() != nil {
					return
				}
				sink.id = strconv.FormatInt(n.seq, 10)
				if !yield(n.e, n.err) || n.err != nil {
					return
				}
			}
		}
		// Encode returns the turn's error after sending it to the client as
		// an error event, or the sink's error once the client has gone;
		// neither is the handler's to report.
		if h.cfg.protocol == protoAGUI {
			_ = agui.Encode(sink, seq, agui.WithThreadID(thread), agui.WithRunID(string(turn)))
		} else {
			_ = vercel.Encode(sink, seq, vercel.WithMessageID(string(turn)))
		}
		return nil
	}, opts...)
}

// sseSink adapts router.SSEStream to the encoders' Sink.
type sseSink struct {
	s   *router.SSEStream
	id  string
	err error
}

func (k *sseSink) Event(name, data string) error {
	if k.err != nil {
		return k.err
	}
	k.err = k.s.Send(router.Event{ID: k.id, Event: name, Data: data})
	return k.err
}

func (k *sseSink) Flush() {}
