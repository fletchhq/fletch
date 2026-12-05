package router

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"time"
)

// Observer sees every request the router serves, for traces and metrics.
// Its methods use only standard library types, so an implementation does
// not need to import router. Methods are called from many goroutines at
// once and must not block.
type Observer interface {
	// StartRequest is called once the request is matched, before middleware
	// and the handler run. pattern is the matched route's pattern, a
	// mount's prefix followed by "/", or "" when nothing matched. The
	// returned context replaces the request's. end gets the status written
	// (200 when the handler wrote none, 101 after a hijack) and, when the
	// handler panicked, an error; the panic continues after end returns.
	StartRequest(ctx context.Context, method, pattern string) (context.Context, func(status int, err error))
}

// Option configures New.
type Option func(*state)

// WithErrorReporter sets a function that receives every server-side error a
// typed handler returns: those answered with a 5xx status, including a
// StatusError with a 5xx Status, and render or encode failures. Client
// errors (bind failures, a failed Authorize, 4xx StatusErrors) are not
// reported. fn runs on the request goroutine and must not block; a panic in
// it is recovered.
func WithErrorReporter(fn func(ctx context.Context, err error)) Option {
	return func(s *state) { s.errReporter = fn }
}

// WithRenderObserver sets a function that times every page a typed HTML
// or page route renders: page is the Renderer's type, such as
// "views.Board", d the time Render took, and err its error. fn runs on the
// request goroutine after the render and must not block.
func WithRenderObserver(fn func(ctx context.Context, page string, d time.Duration, err error)) Option {
	return func(s *state) { s.renderHook = fn }
}

// render renders page into w with the request context, timed for the
// render observer when there is one.
func (c *Ctx) render(page Renderer, w io.Writer) error {
	ctx := c.Context()
	if c.st == nil || c.st.renderHook == nil {
		return page.Render(ctx, w)
	}
	start := time.Now()
	err := page.Render(ctx, w)
	c.st.renderHook(ctx, reflect.TypeOf(page).String(), time.Since(start), err)
	return err
}

// WithObserver sets the Observer that sees every request.
func WithObserver(o Observer) Option { return func(s *state) { s.observer = o } }

func (s *state) observe(c *Ctx, pattern string) func() {
	ctx, end := s.observer.StartRequest(c.r.Context(), c.r.Method, pattern)
	sw := &statusRecorder{ResponseWriter: c.w}
	c.w, c.r = sw, c.r.WithContext(ctx)
	return func() {
		if v := recover(); v != nil {
			status := sw.status
			if status == 0 {
				status = http.StatusInternalServerError
			}
			end(status, fmt.Errorf("router: handler panicked: %v", v))
			panic(v)
		}
		end(sw.code(), nil)
	}
}

// statusRecorder records the status a handler writes. It keeps the
// optional interfaces a WebSocket upgrade and streaming need.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (w *statusRecorder) code() int {
	if w.status == 0 {
		return http.StatusOK
	}
	return w.status
}

func (w *statusRecorder) WriteHeader(code int) {
	if w.status == 0 && code >= 200 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusRecorder) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusRecorder) Flush() {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if w.status == 0 {
		w.status = http.StatusSwitchingProtocols
	}
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *statusRecorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }
