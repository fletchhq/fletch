package fletch

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/fletchhq/fletch/data"
)

// requestIDHeaderKey is RequestIDHeader in canonical form, for direct
// header map access without canonicalizing on every request.
const requestIDHeaderKey = "X-Request-Id"

const requestIDLen = 26

const base32Alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567"

// putRequestID fills b with 128 random bits in the alphabet and length of
// crypto/rand.Text. The bits come from the runtime's per-thread ChaCha8
// generator, which is seeded from the OS and costs no system call; request
// IDs need to be unique and hard to guess, not secret.
func putRequestID(b *[requestIDLen]byte) {
	hi, lo := mathrand.Uint64(), mathrand.Uint64()
	for i := range 12 {
		b[i] = base32Alphabet[hi&31]
		hi >>= 5
	}
	b[12] = base32Alphabet[(hi&15)|(lo&1)<<4]
	lo >>= 1
	for i := 13; i < requestIDLen; i++ {
		b[i] = base32Alphabet[lo&31]
		lo >>= 5
	}
}

func newRequestID() string {
	var b [requestIDLen]byte
	putRequestID(&b)
	return string(b[:])
}

// requestEnv builds the context values every request of the app carries and
// that do not depend on the request: the render environment, the app, the
// Live observer, and the database. They are built once, so the default
// middleware attaches them with one context node instead of one per value.
func (a *App) requestEnv(env *renderEnv) context.Context {
	ctx := withRenderEnv(context.Background(), env)
	ctx = context.WithValue(ctx, appKey{}, a)
	if a.obs != nil {
		ctx = context.WithValue(ctx, liveObserverKey{}, &liveTarget{a.obs.LiveObserver()})
	}
	if a.db != nil {
		ctx = data.WithDB(ctx, a.db)
	}
	return ctx
}

// defaultMiddleware is the app's request ID, panic recovery, request
// context values, and streaming-response tracking in one handler. All the
// per-request state lives in one allocation.
func (a *App) defaultMiddleware(static context.Context) func(http.Handler) http.Handler {
	redact := a.redactPanics
	set := &a.streams
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st := &requestState{}
			st.ctx.parent = r.Context()
			st.ctx.static = static
			st.ctx.r = r
			if v := r.Header[requestIDHeaderKey]; len(v) > 0 && validRequestID(v[0]) {
				st.ctx.id = v[0]
			} else {
				putRequestID(&st.idb)
				st.ctx.id = unsafe.String(&st.idb[0], requestIDLen)
			}
			st.idv[0] = st.ctx.id
			w.Header()[requestIDHeaderKey] = st.idv[:]
			st.w = respWriter{ResponseWriter: w, set: set, ctx: &st.ctx, streamID: -1}
			defer st.finish(r, w, redact)
			next.ServeHTTP(&st.w, r.WithContext(&st.ctx))
		})
	}
}

type requestState struct {
	ctx requestCtx
	w   respWriter
	idv [1]string
	idb [requestIDLen]byte
}

func (st *requestState) finish(r *http.Request, w http.ResponseWriter, redact bool) {
	v := recover()
	if st.w.streamID >= 0 {
		st.w.set.remove(st.w.streamID)
	}
	st.ctx.end()
	if v == nil {
		return
	}
	if v == http.ErrAbortHandler {
		panic(v)
	}
	stack := string(debug.Stack())
	if pt, ok := st.ctx.Value(panicTraceKey{}).(*panicTrace); ok {
		pt.value, pt.typ, pt.stack = fmt.Sprint(v), fmt.Sprintf("%T", v), stack
	}
	if redact {
		v = redacted
	}
	slog.Error("fletch: handler panicked", "panic", v, "request_id", st.ctx.id,
		"method", r.Method, "path", r.URL.Path, "stack", stack)
	if !st.w.wrote {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}

// closedCh is the Done channel of a request context whose handler has
// returned before anything asked for Done.
var closedCh = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

type cancelChild struct {
	ctx    context.Context
	cancel context.CancelFunc
}

// requestCtx is the request context the default middleware installs. It
// answers the request ID and request line itself, the app's static values
// from static, and everything else from parent. It becomes cancelable, by
// deriving a child of parent, only when something asks for Done or the app
// cancels a streaming response, so a request nobody waits on pays nothing
// for it.
type requestCtx struct {
	parent context.Context
	static context.Context
	id     string
	r      *http.Request
	child  atomic.Pointer[cancelChild]
	ended  atomic.Bool

	// Set instead of r on App.ServeFast.
	fast         *fastRequest
	method, path string
}

// fastLine is the request line of a request served by App.ServeFast.
type fastLine struct{ method, path string }

// end marks the request finished, as net/http cancels a request context once
// ServeHTTP returns. A child made concurrently with end is canceled by
// whichever of end and cancelable sees the other's write.
func (c *requestCtx) end() {
	c.ended.Store(true)
	if ch := c.child.Load(); ch != nil {
		ch.cancel()
	}
}

func (c *requestCtx) cancelable() *cancelChild {
	if ch := c.child.Load(); ch != nil {
		return ch
	}
	parent := c.parent
	if c.fast != nil {
		parent = c.fast.cancelParent()
	}
	ctx, cancel := context.WithCancel(parent)
	ch := &cancelChild{ctx: ctx, cancel: cancel}
	if c.child.CompareAndSwap(nil, ch) {
		if c.ended.Load() {
			cancel()
		}
		return ch
	}
	cancel()
	return c.child.Load()
}

func (c *requestCtx) cancel() { c.cancelable().cancel() }

func (c *requestCtx) Deadline() (time.Time, bool) { return c.parent.Deadline() }

func (c *requestCtx) Done() <-chan struct{} {
	if c.child.Load() == nil && c.ended.Load() {
		return closedCh
	}
	return c.cancelable().ctx.Done()
}

func (c *requestCtx) Err() error {
	if ch := c.child.Load(); ch != nil {
		return ch.ctx.Err()
	}
	if c.ended.Load() {
		return context.Canceled
	}
	return c.parent.Err()
}

// Value looks in the child, once there is one, rather than in parent, so
// that context.WithCancel on this context finds the child's cancelCtx and
// links to it without starting a goroutine.
func (c *requestCtx) Value(key any) any {
	switch key.(type) {
	case requestIDKey:
		return c.id
	case requestLineKey:
		if c.fast != nil {
			return fastLine{c.method, c.path}
		}
		return c.r
	}
	if v := c.static.Value(key); v != nil {
		return v
	}
	if ch := c.child.Load(); ch != nil {
		return ch.ctx.Value(key)
	}
	return c.parent.Value(key)
}

func (c *requestCtx) String() string { return "fletch.requestCtx" }

// respWriter records that a response started, for panic recovery, and
// registers the request for cancellation at shutdown once the response
// turns out to be an event stream. It keeps the optional interfaces a
// WebSocket upgrade and streaming need.
type respWriter struct {
	http.ResponseWriter
	set      *streamSet
	ctx      *requestCtx
	streamID int
	wrote    bool
	checked  bool
}

func (w *respWriter) check() {
	if w.checked {
		return
	}
	w.checked = true
	if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		w.streamID = w.set.add(w.ctx.cancel)
	}
}

func (w *respWriter) WriteHeader(code int) {
	w.check()
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *respWriter) Write(b []byte) (int, error) {
	w.check()
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *respWriter) WriteString(s string) (int, error) {
	w.check()
	w.wrote = true
	return io.WriteString(w.ResponseWriter, s)
}

func (w *respWriter) Flush() {
	w.check()
	w.wrote = true
	http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *respWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.wrote = true
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *respWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
