package fletch

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"time"
	"unsafe"

	"github.com/fletchhq/fletch/httpengine"
	"github.com/fletchhq/fletch/router"
)

// WithFastServer serves the app with httpengine instead of net/http's
// server: HTTP/1.1 with pipelined batches answered in one write, epoll or
// kqueue event loops on Linux and macOS, and HTTP/2 over TLS and h2c.
// Typed routes whose only middleware is the app's default run without an
// *http.Request (see App.ServeFast); every other request, such as Live,
// SSE, forms, sessions, mounts, or a route with its own middleware, goes
// through httpengine's net/http adapter unchanged. opts configure the
// server; the app sets its handlers. In dev mode every request takes the
// adapter, so the request log and dashboard see it.
func WithFastServer(opts ...httpengine.Option) Option {
	return func(a *App) {
		a.fastServer = true
		a.fastOpts = append(a.fastOpts, opts...)
	}
}

// httpServer is what serveWith needs of *http.Server and *httpengine.Server.
type httpServer interface {
	Serve(net.Listener) error
	Shutdown(context.Context) error
	RegisterOnShutdown(func())
}

func (a *App) listen(addr string) (net.Listener, error) {
	if a.fastServer {
		return httpengine.Listen("tcp", addr)
	}
	return net.Listen("tcp", addr)
}

func (a *App) newServer(handler http.Handler, dev bool) httpServer {
	if !a.fastServer {
		return &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	}
	opts := append([]httpengine.Option{httpengine.WithReadHeaderTimeout(10 * time.Second)}, a.fastOpts...)
	opts = append(opts, httpengine.WithHandler(handler))
	if !dev {
		var fast httpengine.FastHandler = httpengine.FastHandlerFunc(a.ServeFast)
		if a.hasInlineRoutes() {
			fast = a
		}
		opts = append(opts, httpengine.WithFastHandler(fast))
	}
	return httpengine.New(opts...)
}

// hasInlineRoutes reports whether InlineFast can ever be true, so a server
// for an app without inline routes never asks.
func (a *App) hasInlineRoutes() bool {
	if a.fast == nil {
		return false
	}
	for _, r := range a.router.RouteTable() {
		if r.Inline {
			return true
		}
	}
	return false
}

// ServeFast serves x without building an *http.Request when its route is a
// typed route whose only middleware is the app's default (request ID,
// panic recovery, request context): the router's ServeFast, with the
// default middleware's work done here instead. It returns false, having
// done nothing, for every other request, which the caller then serves with
// Handler(). An app with an Observability middleware never serves fast.
// It makes the app an httpengine.FastHandler for a server of your own.
func (a *App) ServeFast(x *httpengine.Context) bool {
	if a.fast == nil {
		return false
	}
	if live, ready := a.healthPaths(); live != "" || ready != "" {
		if p := x.Path(); p == live || p == ready {
			return false
		}
	}
	return a.router.ServeFast(x, a.fast)
}

// InlineFast reports whether ServeFast serves x with a typed route
// registered through router.Router.Inline, so an httpengine event loop can
// serve it on the loop itself. It makes the app an httpengine.InlineHandler.
func (a *App) InlineFast(x *httpengine.Context) bool {
	if a.fast == nil {
		return false
	}
	if live, ready := a.healthPaths(); live != "" || ready != "" {
		if p := x.Path(); p == live || p == ready {
			return false
		}
	}
	return a.router.InlineFast(x)
}

// fastScope is the default middleware for router.ServeFast.
type fastScope struct {
	static context.Context
	set    *streamSet
	redact bool
}

func newFastScope(static context.Context, a *App) *fastScope {
	if a.obs != nil {
		if _, wraps := a.obs.(interface {
			Middleware() func(http.Handler) http.Handler
		}); wraps {
			return nil
		}
	}
	return &fastScope{static: static, set: &a.streams, redact: a.redactPanics}
}

// fastRequest is all the per-request state of the fast path, in one
// allocation.
type fastRequest struct {
	ctx requestCtx
	w   *respWriter
	hx  *httpengine.Context
	idb [requestIDLen]byte
}

// cancelParent is the parent of the request context's cancelable child:
// the engine's request context, which ends when the client goes away. It is
// asked for only when something waits on the request, so a request nobody
// waits on never starts the engine's client watch.
func (st *fastRequest) cancelParent() context.Context {
	if st.hx != nil && !st.ctx.ended.Load() {
		return st.hx.Context()
	}
	return st.ctx.parent
}

func (s *fastScope) Enter(x router.FastExchange) context.Context {
	st := &fastRequest{}
	st.ctx.parent = context.Background()
	st.ctx.static = s.static
	st.ctx.fast = st
	st.ctx.method, st.ctx.path = x.Method(), x.Path()
	if hx, ok := x.(*httpengine.Context); ok {
		st.hx = hx
		if v := hx.Header(requestIDHeaderKey); len(v) > 0 && validRequestID(string(v)) {
			st.ctx.id = string(v)
		}
	}
	if st.ctx.id == "" {
		putRequestID(&st.idb)
		st.ctx.id = unsafe.String(&st.idb[0], requestIDLen)
	}
	x.SetHeader(requestIDHeaderKey, st.ctx.id)
	return &st.ctx
}

// EnterLazy sets the request ID header, the client's when it is valid, as
// Enter does, without building the request context: Context builds it if
// the route asks.
func (s *fastScope) EnterLazy(x router.FastExchange) {
	hx, ok := x.(*httpengine.Context)
	if !ok {
		x.SetHeader(requestIDHeaderKey, newRequestID())
		return
	}
	if v := hx.Header(requestIDHeaderKey); len(v) > 0 && validRequestID(string(v)) {
		hx.SetHeaderBytes(requestIDHeaderKey, v)
		return
	}
	var id [requestIDLen]byte
	putRequestID(&id)
	hx.SetHeaderBytes(requestIDHeaderKey, id[:])
}

// Context builds the request context of a request EnterLazy saw, with the
// request ID it set.
func (s *fastScope) Context(x router.FastExchange) context.Context {
	st := &fastRequest{}
	st.ctx.parent = context.Background()
	st.ctx.static = s.static
	st.ctx.fast = st
	st.ctx.method, st.ctx.path = x.Method(), x.Path()
	if hx, ok := x.(*httpengine.Context); ok {
		st.hx = hx
		if id := hx.ResponseHeader(requestIDHeaderKey); len(id) == requestIDLen {
			copy(st.idb[:], id)
			st.ctx.id = unsafe.String(&st.idb[0], requestIDLen)
		} else {
			st.ctx.id = string(id)
		}
	} else {
		st.ctx.id = x.ResponseWriter().Header().Get(requestIDHeaderKey)
	}
	return &st.ctx
}

// ResponseWriter wraps a route's net/http writer as the default middleware
// does, so an event stream started on the fast path still ends at shutdown.
func (s *fastScope) ResponseWriter(ctx context.Context, w http.ResponseWriter) http.ResponseWriter {
	rc := ctx.(*requestCtx)
	rc.fast.w = &respWriter{ResponseWriter: w, set: s.set, ctx: rc, streamID: -1}
	return rc.fast.w
}

// Exit ends the request context, if the route had one built, and answers a
// panic with 500.
func (s *fastScope) Exit(ctx context.Context, x router.FastExchange, v any) {
	rc, _ := ctx.(*requestCtx)
	if rc != nil {
		if w := rc.fast.w; w != nil && w.streamID >= 0 {
			s.set.remove(w.streamID)
		}
		rc.end()
	}
	if v == nil {
		return
	}
	if v == http.ErrAbortHandler {
		panic(v)
	}
	if rc == nil {
		rc = s.Context(x).(*requestCtx)
		rc.end()
	}
	stack := string(debug.Stack())
	if pt, ok := rc.Value(panicTraceKey{}).(*panicTrace); ok {
		pt.value, pt.typ, pt.stack = fmt.Sprint(v), fmt.Sprintf("%T", v), stack
	}
	if s.redact {
		v = redacted
	}
	slog.Error("fletch: handler panicked", "panic", v, "request_id", rc.id,
		"method", rc.method, "path", rc.path, "stack", stack)
	hx, ok := x.(*httpengine.Context)
	if !ok || hx.Started() {
		return
	}
	hx.ResetResponse()
	hx.SetHeader(requestIDHeaderKey, rc.id)
	hx.SetContentType("text/plain; charset=utf-8")
	hx.SetHeader("X-Content-Type-Options", "nosniff")
	hx.SetStatus(http.StatusInternalServerError)
	hx.WriteString(http.StatusText(http.StatusInternalServerError) + "\n")
}
