package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Event is one Server-Sent Event. Empty fields are omitted. Data may span
// several lines.
type Event struct {
	ID    string
	Event string
	Data  string
	// Retry tells the client how long to wait before reconnecting.
	Retry time.Duration
}

// ErrSSEUnsupported is returned by SSE when the response writer cannot flush.
var ErrSSEUnsupported = errors.New("router: response writer does not support streaming")

// ErrSSEInvalidEvent is returned by Send for an ID or event name with a
// newline.
var ErrSSEInvalidEvent = errors.New("router: invalid SSE event field")

// DefaultSSEHeartbeat is how often SSE sends a keep-alive comment.
const DefaultSSEHeartbeat = 15 * time.Second

// SSEOption configures SSE.
type SSEOption func(*sseConfig)

type sseConfig struct {
	heartbeat time.Duration
	shutdown  context.Context
}

// SSEHeartbeat sets how often an idle stream sends a ": keep-alive" comment
// so proxies keep the connection open. Zero or less turns heartbeats off.
func SSEHeartbeat(d time.Duration) SSEOption { return func(c *sseConfig) { c.heartbeat = d } }

// SSEShutdown ends the stream when ctx is done, such as the application's
// shutdown context. http.Server.Shutdown waits for active requests and does
// not cancel their contexts, so a long-lived stream needs this to let the
// server drain.
func SSEShutdown(ctx context.Context) SSEOption { return func(c *sseConfig) { c.shutdown = ctx } }

// SSEStream writes events to one client. Its methods are safe for concurrent
// use.
type SSEStream struct {
	mu     sync.Mutex
	rc     *http.ResponseController
	w      http.ResponseWriter
	cancel context.CancelFunc
	err    error
	last   string
}

// LastEventID returns the Last-Event-ID the client sent on reconnect, or "".
func (s *SSEStream) LastEventID() string { return s.last }

func (s *SSEStream) write(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	if _, err := s.w.Write([]byte(text)); err != nil {
		s.err = err
	} else if err := s.rc.Flush(); err != nil {
		s.err = err
	}
	if s.err != nil {
		s.cancel()
	}
	return s.err
}

// Send writes one event and flushes it. It returns an error once the client
// has gone away.
func (s *SSEStream) Send(ev Event) error {
	if strings.ContainsAny(ev.ID, "\r\n") || strings.ContainsAny(ev.Event, "\r\n") {
		return ErrSSEInvalidEvent
	}
	var b strings.Builder
	if ev.ID != "" {
		b.WriteString("id: " + ev.ID + "\n")
	}
	if ev.Event != "" {
		b.WriteString("event: " + ev.Event + "\n")
	}
	if ev.Retry > 0 {
		b.WriteString("retry: " + strconv.FormatInt(ev.Retry.Milliseconds(), 10) + "\n")
	}
	if ev.Data != "" || (ev.ID == "" && ev.Event == "" && ev.Retry == 0) {
		data := strings.ReplaceAll(strings.ReplaceAll(ev.Data, "\r\n", "\n"), "\r", "\n")
		for _, line := range strings.Split(data, "\n") {
			b.WriteString("data: " + line + "\n")
		}
	}
	b.WriteString("\n")
	return s.write(b.String())
}

// Comment writes a comment line, which clients ignore.
func (s *SSEStream) Comment(text string) error {
	text = strings.NewReplacer("\r", " ", "\n", " ").Replace(text)
	return s.write(": " + text + "\n\n")
}

// SSE starts a Server-Sent Events response and runs fn until it returns, the
// client disconnects, or the SSEShutdown context ends. fn gets a context that
// is canceled on disconnect or shutdown and a stream to send events on. SSE
// sends a heartbeat comment every DefaultSSEHeartbeat (see SSEHeartbeat).
//
// SSE returns fn's error. A client disconnect or shutdown is not an error:
// it returns nil. It returns ErrSSEUnsupported, before writing anything,
// when the response cannot be flushed. Do not write to the Ctx while fn runs.
func SSE(c *Ctx, fn func(ctx context.Context, s *SSEStream) error, opts ...SSEOption) error {
	c.check()
	cfg := sseConfig{heartbeat: DefaultSSEHeartbeat}
	for _, o := range opts {
		o(&cfg)
	}
	if !canFlush(c.rw()) {
		return ErrSSEUnsupported
	}
	rc := http.NewResponseController(c.rw())
	ctx, cancel := context.WithCancel(c.req().Context())
	defer cancel()
	if cfg.shutdown != nil {
		stop := context.AfterFunc(cfg.shutdown, cancel)
		defer stop()
	}
	h := c.rw().Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	c.rw().WriteHeader(http.StatusOK)
	s := &SSEStream{rc: rc, w: c.rw(), cancel: cancel, last: c.req().Header.Get("Last-Event-ID")}
	if err := s.write(""); err != nil {
		return nil
	}

	var wg sync.WaitGroup
	if cfg.heartbeat > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(cfg.heartbeat)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if s.Comment("keep-alive") != nil {
						return
					}
				}
			}
		}()
	}
	err := fn(ctx, s)
	cancel()
	wg.Wait()
	if err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) && ctx.Err() != nil {
		return nil
	}
	if err != nil {
		return fmt.Errorf("router: sse: %w", err)
	}
	return nil
}

// canFlush reports whether w, or a writer it wraps, can flush, without
// sending anything.
func canFlush(w http.ResponseWriter) bool {
	for {
		switch v := w.(type) {
		case http.Flusher:
			return true
		case interface{ FlushError() error }:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = v.Unwrap()
		default:
			return false
		}
	}
}
