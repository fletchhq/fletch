package httpengine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// streamThreshold is how much body a net/http handler may write before the
// response is committed and streamed with chunked framing.
const streamThreshold = 64 << 10

// serveAdapter runs the http.Handler for the request in x.
func (c *conn) serveAdapter(x *Context) {
	x.toMap()
	req := x.Request()
	if req.URL == nil {
		c.writeError(&parseError{http.StatusBadRequest, "invalid request target"})
		return
	}
	c.runHandler(func() { c.srv.cfg.handler.ServeHTTP(&x.rw, req) })
	if !c.hijacked {
		c.finishAdapter(x)
	}
}

// runHandler runs fn, turning a panic into a closed connection as net/http
// does, logged unless it is http.ErrAbortHandler.
func (c *conn) runHandler(fn func()) {
	defer func() {
		if v := recover(); v != nil {
			c.closeAfter = true
			c.ctx.rw.aborted = true
			if v != http.ErrAbortHandler {
				slog.Error("httpengine: handler panicked", "panic", v, "remote", c.remoteAddr(), "stack", string(debug.Stack()))
			}
		}
	}()
	fn()
}

type responseWriter struct {
	x           *Context
	status      int
	wroteHeader bool
	committed   bool
	chunked     bool
	declared    int64
	written     int64
	handlerDone bool
	aborted     bool
}

func (rw *responseWriter) Header() http.Header {
	rw.x.toMap()
	return rw.x.hmap
}

func (rw *responseWriter) WriteHeader(code int) {
	x := rw.x
	c := x.c
	if c.hijacked || rw.handlerDone || rw.wroteHeader {
		return
	}
	if code < 100 || code > 999 {
		panic(fmt.Sprintf("invalid WriteHeader code %v", code))
	}
	x.toMap()
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		if code == http.StatusContinue {
			if !c.req.expect || c.body.sent100 {
				return
			}
			c.body.sent100 = true
		}
		b := appendStatusLine(c.out, 1, code)
		b = appendHeaderMap(b, x.hmap, nil)
		c.out = append(b, '\r', '\n')
		_ = c.flushNow()
		return
	}
	rw.wroteHeader, rw.status, rw.declared = true, code, -1
	if v := x.hmap.Get("Content-Length"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			rw.declared = n
		} else {
			delete(x.hmap, "Content-Length")
		}
	}
}

func (rw *responseWriter) Write(p []byte) (int, error) {
	x := rw.x
	c := x.c
	if c.hijacked {
		return 0, http.ErrHijacked
	}
	if rw.handlerDone {
		return 0, errors.New("httpengine: Write after the handler returned")
	}
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	if !bodyAllowed(rw.status) {
		return 0, http.ErrBodyNotAllowed
	}
	rw.written += int64(len(p))
	if rw.declared >= 0 && rw.written > rw.declared {
		return 0, http.ErrContentLength
	}
	if c.isHead() {
		return len(p), nil
	}
	if !rw.committed {
		x.body = append(x.body, p...)
		if len(x.body) >= streamThreshold {
			rw.commit(true)
			if err := c.flushNow(); err != nil {
				return 0, err
			}
		}
		return len(p), nil
	}
	rw.appendChunk(p)
	if len(c.out) >= writeHighWater {
		if err := c.flushNow(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (rw *responseWriter) appendChunk(p []byte) {
	c := rw.x.c
	if len(p) == 0 {
		return
	}
	if rw.chunked {
		c.out = strconv.AppendInt(c.out, int64(len(p)), 16)
		c.out = append(c.out, '\r', '\n')
		c.out = append(c.out, p...)
		c.out = append(c.out, '\r', '\n')
		return
	}
	c.out = append(c.out, p...)
}

// commit queues the response head. A response that streams and has no
// Content-Length is chunked on HTTP/1.1 and ends with the connection on
// HTTP/1.0.
func (rw *responseWriter) commit(streaming bool) {
	x := rw.x
	c := x.c
	rw.committed = true
	h := x.hmap
	status := rw.status
	if _, ok := h["Content-Type"]; !ok && bodyAllowed(status) && len(x.body) > 0 {
		h["Content-Type"] = []string{http.DetectContentType(x.body[:min(len(x.body), 512)])}
	}
	for _, v := range h["Connection"] {
		if strings.Contains(strings.ToLower(v), "close") {
			c.closeAfter = true
		}
	}
	b := appendStatusLine(c.out, c.req.minor, status)
	b = c.appendCommonHeaders(b, x)
	b = appendHeaderMap(b, h, x)
	if status == http.StatusSwitchingProtocols {
		for _, v := range h["Connection"] {
			b = appendHeaderLine(b, "Connection", v)
		}
	}
	if bodyAllowed(status) {
		switch {
		case rw.declared >= 0:
			b = appendContentLength(b, rw.declared)
		case !streaming && c.isHead():
			b = appendContentLength(b, rw.written)
		case !streaming:
			b = appendContentLength(b, int64(len(x.body)))
		case c.req.minor == 1:
			b = append(b, "Transfer-Encoding: chunked\r\n"...)
			rw.chunked = true
		default:
			c.closeAfter = true
		}
	}
	if status != http.StatusSwitchingProtocols {
		b = c.appendConnection(b)
	}
	c.out = append(b, '\r', '\n')
	if !c.isHead() && bodyAllowed(status) {
		if rw.chunked {
			rw.appendChunk(x.body)
		} else {
			c.appendBody(x.body)
		}
	}
	x.body = x.body[:0]
}

func appendContentLength(b []byte, n int64) []byte {
	b = append(b, "Content-Length: "...)
	b = strconv.AppendInt(b, n, 10)
	return append(b, '\r', '\n')
}

// appendHeaderMap writes h sorted by key, leaving out the framing headers
// the server writes itself and any key that is not a valid token.
func appendHeaderMap(b []byte, h http.Header, x *Context) []byte {
	var keys []string
	if x != nil {
		keys = x.keyScratch[:0]
	}
	for k := range h {
		switch k {
		case "Content-Length", "Transfer-Encoding", "Connection", "Trailer":
			continue
		}
		if validHeaderKey(k) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		for _, v := range h[k] {
			b = appendHeaderLine(b, k, v)
		}
	}
	if x != nil {
		clear(keys)
		x.keyScratch = keys[:0]
	}
	return b
}

// finishAdapter completes the response once the handler has returned.
func (c *conn) finishAdapter(x *Context) {
	rw := &x.rw
	if rw.aborted {
		rw.handlerDone = true
		if !rw.committed {
			x.body = x.body[:0]
		}
		return
	}
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	if !rw.committed {
		rw.commit(false)
	} else if rw.chunked {
		c.out = append(c.out, "0\r\n\r\n"...)
	}
	if rw.declared >= 0 && rw.written < rw.declared && !c.isHead() && bodyAllowed(rw.status) {
		c.closeAfter = true
	}
	rw.handlerDone = true
}

// Flush sends the head and the body written so far.
func (rw *responseWriter) Flush() { _ = rw.FlushError() }

// FlushError is Flush that reports the write error, for
// http.ResponseController.
func (rw *responseWriter) FlushError() error {
	c := rw.x.c
	if c.hijacked {
		return http.ErrHijacked
	}
	if !rw.wroteHeader {
		rw.WriteHeader(http.StatusOK)
	}
	if !rw.committed {
		rw.commit(true)
	}
	return c.flushNow()
}

// Hijack hands the connection to the caller, as net/http's does. Input
// already read past the request comes first from the returned reader.
func (rw *responseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	x := rw.x
	c := x.c
	if c.hijacked {
		return nil, nil, http.ErrHijacked
	}
	if rw.handlerDone {
		return nil, nil, errors.New("httpengine: Hijack after the handler returned")
	}
	c.stopBackgroundRead()
	if rw.wroteHeader && !rw.committed {
		rw.commit(false)
	}
	if err := c.flushNow(); err != nil {
		return nil, nil, err
	}
	c.hijacked = true
	c.state.Store(stateHijacked)
	c.srv.untrack(c)
	nc := c.nc
	_ = nc.SetDeadline(time.Time{})
	var r io.Reader = nc
	if c.r < c.w {
		rest := bytes.Clone(c.rbuf[c.r:c.w])
		c.r = c.w
		r = io.MultiReader(bytes.NewReader(rest), nc)
	}
	return nc, bufio.NewReadWriter(bufio.NewReader(r), bufio.NewWriter(nc)), nil
}

// SetReadDeadline is for http.ResponseController.
func (rw *responseWriter) SetReadDeadline(t time.Time) error {
	c := rw.x.c
	if c.nc == nil {
		if err := c.detach(); err != nil {
			return err
		}
	}
	return c.nc.SetReadDeadline(t)
}

// SetWriteDeadline is for http.ResponseController.
func (rw *responseWriter) SetWriteDeadline(t time.Time) error {
	c := rw.x.c
	if c.nc == nil {
		if err := c.detach(); err != nil {
			return err
		}
	}
	return c.nc.SetWriteDeadline(t)
}

// buildRequest makes the *http.Request of x, as net/http's server would.
func (c *conn) buildRequest(x *Context) *http.Request {
	req := &c.req
	ctx := x.requestContext()
	r, _ := http.NewRequestWithContext(ctx, x.Method(), "/", nil)
	r.Proto = "HTTP/1.1"
	if req.minor == 0 {
		r.Proto = "HTTP/1.0"
	}
	r.ProtoMinor = req.minor
	r.RequestURI = string(req.target)
	r.URL = parseTarget(r.Method, r.RequestURI)
	r.Header = make(http.Header, len(req.headers))
	for _, h := range req.headers {
		key := textproto.CanonicalMIMEHeaderKey(string(h.name))
		if key == "Host" {
			continue
		}
		r.Header[key] = append(r.Header[key], string(h.value))
	}
	r.Host = string(req.host)
	if r.Host == "" && r.URL != nil {
		r.Host = r.URL.Host
	}
	r.Close = !req.keepAlive
	r.RemoteAddr = c.remoteAddr()
	r.TLS = c.tlsState
	switch {
	case req.chunked:
		r.ContentLength = -1
		r.TransferEncoding = []string{"chunked"}
		r.Trailer = declaredTrailers(r.Header)
		delete(r.Header, "Trailer")
		r.Body = &requestBody{c: c, gen: c.served, trailer: r.Trailer}
	case req.contentLength > 0:
		r.ContentLength = req.contentLength
		r.Body = &requestBody{c: c, gen: c.served}
	default:
		r.Body = http.NoBody
	}
	return r
}

func parseTarget(method, target string) *url.URL {
	if method == http.MethodConnect && !strings.HasPrefix(target, "/") {
		return &url.URL{Host: target}
	}
	u, err := url.ParseRequestURI(target)
	if err != nil {
		return nil
	}
	return u
}

// requestBody is Request.Body: it reads through the connection's buffer
// and fails once its request is over.
type requestBody struct {
	c       *conn
	gen     int
	closed  bool
	trailer http.Header
}

var errBodyClosed = errors.New("http: invalid Read on closed Body")

func (b *requestBody) Read(p []byte) (int, error) {
	c := b.c
	if b.closed || c.served != b.gen || c.hijacked || c.ctx.rw.handlerDone {
		return 0, errBodyClosed
	}
	n, err := c.readBody(p)
	if err == io.EOF {
		if b.trailer != nil {
			mergeTrailers(b.trailer, c.ctx.trailers)
			b.trailer = nil
		}
		c.ctx.rctx.bodyDone()
	} else if err == errBodyLimit {
		err = &http.MaxBytesError{Limit: c.srv.cfg.maxBodyBytes}
	}
	return n, err
}

func (b *requestBody) Close() error {
	b.closed = true
	return nil
}

// declaredTrailers is the Request.Trailer of a request that may carry
// trailers: the keys its Trailer header announces, with nil values, as
// net/http gives. It is never nil, so a shallow copy of the request, as
// WithContext makes, still sees the values filled in at the end of the body.
func declaredTrailers(h http.Header) http.Header {
	t := http.Header{}
	for _, v := range h["Trailer"] {
		for k := range strings.SplitSeq(v, ",") {
			k = textproto.CanonicalMIMEHeaderKey(textproto.TrimString(k))
			switch k {
			case "", "Content-Length", "Transfer-Encoding", "Trailer", "Host":
				continue
			}
			t[k] = nil
		}
	}
	return t
}

// mergeTrailers adds the received trailer fields to dst. A declared key
// that never arrived keeps its nil value, as with net/http.
func mergeTrailers(dst http.Header, fields []kv) {
	for _, f := range fields {
		k := textproto.CanonicalMIMEHeaderKey(f.key)
		dst[k] = append(dst[k], f.value)
	}
}

// reqContext is the request context. It is canceled when the handler
// returns; a goroutine watching for the client to go away starts only when
// something asks for Done, so most requests never pay for one.
type reqContext struct {
	c     *conn
	mu    sync.Mutex
	done  chan struct{}
	err   error
	watch bool
	bg    *bgRead
	after []*afterFunc
}

type afterFunc struct{ f func() }

func newReqContext(c *conn) *reqContext { return &reqContext{c: c} }

func (rc *reqContext) Deadline() (time.Time, bool) { return time.Time{}, false }

func (rc *reqContext) Done() <-chan struct{} {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.done == nil {
		rc.done = make(chan struct{})
		if rc.err != nil {
			close(rc.done)
		} else {
			rc.watch = true
			if rc.c.body.done {
				rc.startWatchLocked()
			}
		}
	}
	return rc.done
}

func (rc *reqContext) Err() error {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.err
}

func (rc *reqContext) Value(key any) any {
	if key == http.LocalAddrContextKey {
		return rc.c.local
	}
	if base := rc.c.srv.cfg.baseContext; base != nil {
		return base.Value(key)
	}
	return nil
}

func (rc *reqContext) String() string { return "httpengine.requestContext" }

func (rc *reqContext) cancel(err error) {
	rc.mu.Lock()
	if rc.err != nil {
		rc.mu.Unlock()
		return
	}
	rc.err = err
	if rc.done != nil {
		close(rc.done)
	}
	after := rc.after
	rc.after = nil
	var fs []func()
	for _, a := range after {
		if a.f != nil {
			fs = append(fs, a.f)
			a.f = nil
		}
	}
	rc.mu.Unlock()
	for _, f := range fs {
		f()
	}
}

// AfterFunc lets context.WithCancel and context.AfterFunc on the request
// context link to it without a goroutine waiting on Done. The funcs they
// pass only cancel a context, so cancel runs them in place.
func (rc *reqContext) AfterFunc(f func()) (stop func() bool) {
	rc.mu.Lock()
	if rc.err != nil {
		rc.mu.Unlock()
		go f()
		return func() bool { return false }
	}
	a := &afterFunc{f: f}
	rc.after = append(rc.after, a)
	rc.mu.Unlock()
	return func() bool {
		rc.mu.Lock()
		defer rc.mu.Unlock()
		stopped := a.f != nil
		a.f = nil
		return stopped
	}
}

// resumeWatch moves a watch the event loop was keeping to a background
// read, once the connection has left the loop.
func (rc *reqContext) resumeWatch() {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.watch && rc.err == nil {
		rc.startWatchLocked()
	}
}

func (rc *reqContext) end() { rc.cancel(context.Canceled) }

// bodyDone starts the client watch a caller asked for while the body was
// still being read.
func (rc *reqContext) bodyDone() {
	if rc == nil {
		return
	}
	rc.mu.Lock()
	defer rc.mu.Unlock()
	if rc.watch && rc.err == nil {
		rc.startWatchLocked()
	}
}

type bgRead struct {
	done chan struct{}
	b    [1]byte
	n    int
	err  error
}

// startWatchLocked reads one byte in the background, as net/http does: an
// error means the client went away; a byte is the start of the next
// request, kept for later. On an event loop the loop watches instead; a
// handler running on the loop itself detaches the connection first.
func (rc *reqContext) startWatchLocked() {
	c := rc.c
	if rc.bg != nil || c.hijacked || c.h2 {
		return
	}
	if c.nc == nil {
		if c.rc == nil || c.r < c.w || c.watchOnLoop(rc) {
			return
		}
		if c.detach() != nil {
			c.closeAfter = true
			return
		}
	}
	bg := &bgRead{done: make(chan struct{})}
	rc.bg = bg
	if c.r < c.w {
		close(bg.done)
		return
	}
	nc := c.nc
	_ = nc.SetReadDeadline(time.Time{})
	go func() {
		defer close(bg.done)
		bg.n, bg.err = nc.Read(bg.b[:])
		if bg.n == 0 && bg.err != nil && !isTimeout(bg.err) {
			rc.cancel(context.Canceled)
		}
	}()
}

var aLongTimeAgo = time.Unix(1, 0)

// stopBackgroundRead stops the client watch, if any, and keeps what it read.
func (c *conn) stopBackgroundRead() {
	rc := c.ctx.rctx
	if rc == nil {
		return
	}
	rc.mu.Lock()
	bg := rc.bg
	rc.watch = false
	rc.mu.Unlock()
	c.stopLoopWatch(rc)
	if bg == nil {
		return
	}
	select {
	case <-bg.done:
	default:
		_ = c.nc.SetReadDeadline(aLongTimeAgo)
		<-bg.done
	}
	rc.mu.Lock()
	rc.bg = nil
	rc.mu.Unlock()
	if bg.n == 1 {
		if c.w == len(c.rbuf) {
			nb := make([]byte, len(c.rbuf)+initialReadBuffer)
			copy(nb, c.rbuf[:c.w])
			c.rbuf = nb
		}
		c.rbuf[c.w] = bg.b[0]
		c.w++
	}
	if bg.err != nil && !isTimeout(bg.err) {
		c.readErr = bg.err
	}
}
