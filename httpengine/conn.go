package httpengine

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	initialReadBuffer = 4 << 10
	writeHighWater    = 64 << 10
	maxDiscardBody    = 256 << 10
	maxInlineBody     = 64 << 10
)

const (
	stateNew int32 = iota
	stateActive
	stateIdle
	stateHijacked
	stateClosed
)

// conn is one client connection. In the goroutine driver nc is set and one
// goroutine runs serve. In the reactor driver nc is nil and an event loop
// feeds it until the connection needs blocking I/O; detach then gives it an
// nc and a goroutine of its own.
type conn struct {
	srv      *Server
	nc       net.Conn
	tlsState *tls.ConnectionState
	remote   string
	local    net.Addr

	rbuf      []byte
	r, w      int
	headInBuf bool
	out       []byte

	req   request
	ctx   Context
	body  bodyState
	state atomic.Int32

	served     int
	headStart  time.Time
	closeAfter bool
	hijacked   bool
	h2         bool
	readErr    error

	rc *reactorConn

	// lenWidth is the Content-Length digit count StartBody reserves: the
	// last one EndBody wrote on the connection.
	lenWidth int

	// Guarded by srv.mu: how Shutdown and Close reach the connection.
	closeNC   net.Conn
	closeLoop *loop
}

type bodyState struct {
	remaining int64
	chunked   bool
	chunkStep int
	done      bool
	err       error
	total     int64
	sent100   bool

	trailerBytes int
}

func newConn(s *Server, nc net.Conn) *conn {
	c := &conn{srv: s, nc: nc, rbuf: make([]byte, initialReadBuffer), lenWidth: 2}
	if nc != nil {
		c.local = nc.LocalAddr()
	}
	c.ctx.c = c
	return c
}

func (c *conn) remoteAddr() string {
	if c.remote == "" {
		if c.nc != nil {
			c.remote = c.nc.RemoteAddr().String()
		} else if c.rc != nil {
			c.remote = c.rc.remoteString()
		}
	}
	return c.remote
}

// serve is the goroutine driver: read, serve every complete request in
// the buffer, write all their responses at once, repeat.
func (c *conn) serve() {
	defer c.finish()
	if tc, ok := c.nc.(*tls.Conn); ok && c.served == 0 {
		if !c.handshake(tc) {
			return
		}
		if c.tlsState.NegotiatedProtocol == "h2" && c.srv.cfg.http2 {
			c.serveH2(nil, nil)
			return
		}
	}
	for {
		c.serveBuffered()
		if c.hijacked {
			return
		}
		if err := c.flush(); err != nil || c.closeAfter || c.readErr != nil {
			return
		}
		if !c.readMore() {
			return
		}
	}
}

func (c *conn) handshake(tc *tls.Conn) bool {
	d := c.srv.cfg.readTimeout
	if d <= 0 {
		d = 10 * time.Second
	}
	_ = tc.SetDeadline(time.Now().Add(d))
	if err := tc.Handshake(); err != nil {
		return false
	}
	_ = tc.SetDeadline(time.Time{})
	st := tc.ConnectionState()
	c.tlsState = &st
	return true
}

// readMore reads into the buffer, growing or compacting it first. It
// reports false when the connection should close.
func (c *conn) readMore() bool {
	if c.r == c.w {
		c.r, c.w = 0, 0
	}
	if !c.makeRoom() {
		return false
	}
	idle := c.r == c.w
	if idle {
		if !c.state.CompareAndSwap(stateActive, stateIdle) && !c.state.CompareAndSwap(stateNew, stateIdle) {
			return false
		}
		if c.srv.shuttingDown() {
			return false
		}
		c.setReadDeadline(true)
	} else {
		c.setReadDeadline(false)
	}
	n, err := c.nc.Read(c.rbuf[c.w:])
	if idle && !c.state.CompareAndSwap(stateIdle, stateActive) {
		return false
	}
	if idle && n > 0 && c.srv.cfg.headerTimeout > 0 {
		c.headStart = time.Now()
	}
	c.w += n
	if err != nil {
		if n == 0 {
			return false
		}
		c.readErr = err
	}
	return true
}

// makeRoom makes space at the end of the read buffer between requests:
// compacting, or growing it up to the header limit.
func (c *conn) makeRoom() bool {
	if c.w < len(c.rbuf) {
		return true
	}
	if c.r > 0 {
		c.w = copy(c.rbuf, c.rbuf[c.r:c.w])
		c.r = 0
		return true
	}
	limit := c.srv.cfg.maxHeaderBytes + initialReadBuffer
	if len(c.rbuf) >= limit {
		c.writeError(errHeaderTooLarge)
		c.flush()
		return false
	}
	nb := make([]byte, min(len(c.rbuf)*2, limit))
	copy(nb, c.rbuf[:c.w])
	c.rbuf = nb
	return true
}

// setReadDeadline bounds the next read: the idle timeout while waiting for
// a request, else the header timeout counted from the head's first byte,
// so a client that trickles bytes cannot extend it.
func (c *conn) setReadDeadline(idle bool) {
	cfg := &c.srv.cfg
	if idle {
		d := cfg.idleTimeout
		if d <= 0 {
			d = cfg.readTimeout
		}
		if d > 0 {
			_ = c.nc.SetReadDeadline(time.Now().Add(d))
		} else if c.served > 0 {
			_ = c.nc.SetReadDeadline(time.Time{})
		}
		return
	}
	if cfg.headerTimeout > 0 {
		if c.headStart.IsZero() {
			c.headStart = time.Now()
		}
		_ = c.nc.SetReadDeadline(c.headStart.Add(cfg.headerTimeout))
	}
}

// setBodyDeadline gives the body the read timeout from the start of its
// request, once the head is read.
func (c *conn) setBodyDeadline() {
	cfg := &c.srv.cfg
	if c.nc == nil || cfg.headerTimeout == cfg.readTimeout {
		return
	}
	if cfg.readTimeout > 0 && !c.headStart.IsZero() {
		_ = c.nc.SetReadDeadline(c.headStart.Add(cfg.readTimeout))
	} else {
		_ = c.nc.SetReadDeadline(time.Time{})
	}
}

var h2Preface = []byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")

// serveBuffered serves the complete requests in the buffer in order,
// queueing their responses in out.
func (c *conn) serveBuffered() {
	for c.r < c.w && !c.closeAfter && !c.hijacked {
		data := c.rbuf[c.r:c.w]
		if c.served == 0 && c.srv.cfg.h2c && c.tlsState == nil && data[0] == 'P' {
			if len(data) < len(h2Preface) && bytes.HasPrefix(h2Preface, data) {
				return
			}
			if bytes.HasPrefix(data, h2Preface) {
				c.r += len(h2Preface)
				if c.nc == nil && c.detach() != nil {
					c.closeAfter = true
					return
				}
				c.hijacked = true
				c.serveH2(nil, nil)
				return
			}
		}
		n, err := parseRequest(data, &c.req, c.srv.cfg.maxHeaderBytes)
		if err != nil {
			c.writeError(err)
			return
		}
		if n == 0 {
			return
		}
		c.r += n
		c.headInBuf = true
		c.serveRequest()
		c.headInBuf = false
		c.headStart = time.Time{}
		c.served++
		if len(c.out) >= writeHighWater && !c.hijacked {
			if err := c.flush(); err != nil {
				c.closeAfter = true
				return
			}
		}
	}
}

func (c *conn) startBody() *parseError {
	req := &c.req
	c.body = bodyState{chunked: req.chunked, remaining: max(req.contentLength, 0)}
	if !req.hasBody() {
		c.body.done = true
	}
	if max := c.srv.cfg.maxBodyBytes; max > 0 && req.contentLength > max {
		return errBodyTooLarge
	}
	return nil
}

var errBodyTooLarge = &parseError{http.StatusRequestEntityTooLarge, "request body too large"}

// serveRequest runs the handlers for the parsed request in c.req.
func (c *conn) serveRequest() {
	req := &c.req
	if perr := c.startBody(); perr != nil {
		c.writeError(perr)
		c.closeAfter = true
		return
	}
	if !req.keepAlive || c.srv.shuttingDown() {
		c.closeAfter = true
	}
	if req.hasBody() {
		c.setBodyDeadline()
	}
	if req.upgrade && c.srv.cfg.h2c && c.tlsState == nil && c.tryH2CUpgrade() {
		return
	}
	x := &c.ctx
	x.reset(c, req)
	if c.srv.cfg.fast != nil && c.runFast(x) {
		return
	}
	c.serveAdapter(x)
	if c.hijacked {
		return
	}
	c.endRequest(x)
}

// runFast runs the FastHandler and, if it served the request, queues its
// response. A panic closes the connection after the earlier responses.
func (c *conn) runFast(x *Context) (served bool) {
	defer func() {
		if v := recover(); v != nil {
			x.dropDirect()
			served = true
			c.closeAfter = true
			if v != http.ErrAbortHandler {
				slog.Error("httpengine: handler panicked", "panic", v, "remote", c.remoteAddr(), "stack", string(debug.Stack()))
			}
		}
	}()
	if !c.srv.cfg.fast.ServeFast(x) {
		x.dropDirect()
		return false
	}
	if !c.hijacked {
		c.finishFast(x)
		c.endRequest(x)
	}
	return true
}

// endRequest ends the request context and drains what the handler left of
// the body, so the next pipelined request starts in the right place.
func (c *conn) endRequest(x *Context) {
	if x.rctx != nil {
		x.rctx.end()
	}
	c.stopBackgroundRead()
	if !c.body.done {
		if c.req.expect && !c.body.sent100 {
			c.closeAfter = true
		} else if !c.discardBody() {
			c.closeAfter = true
		}
	}
}

func (c *conn) discardBody() bool {
	var scratch [4096]byte
	limit := int64(maxDiscardBody)
	for !c.body.done && limit > 0 {
		n, err := c.readBody(scratch[:])
		limit -= int64(n)
		if err != nil {
			return err == io.EOF
		}
	}
	return c.body.done
}

// finishFast queues the response of a FastHandler. One StartBody already
// queued stays, unless the connection's fate changed since its head was
// written.
func (c *conn) finishFast(x *Context) {
	x.AbortBody()
	if x.direct {
		if c.closeDecision() == x.dClose {
			x.direct = false
			return
		}
		x.undirect()
	}
	if x.useMap {
		c.finishAdapter(x)
		return
	}
	status := x.status
	if status == 0 {
		status = http.StatusOK
	}
	b := c.appendHead(c.out, x, status)
	if bodyAllowed(status) {
		b = append(b, "Content-Length: "...)
		b = strconv.AppendInt(b, int64(len(x.body)), 10)
		b = append(b, '\r', '\n')
	}
	b = c.appendConnection(b)
	b = append(b, '\r', '\n')
	c.out = b
	if bodyAllowed(status) && !c.isHead() {
		c.appendBody(x.body)
	}
}

// appendHead appends the status line and the header fields of x before
// Content-Length.
func (c *conn) appendHead(b []byte, x *Context, status int) []byte {
	b = appendStatusLine(b, c.req.minor, status)
	b = c.appendCommonHeaders(b, x)
	if x.ctype != "" {
		b = appendHeaderLine(b, "Content-Type", x.ctype)
	}
	for _, h := range x.hdrs {
		if validHeaderKey(h.key) {
			b = appendHeaderLine(b, h.key, h.value)
		}
	}
	return b
}

func (c *conn) appendCommonHeaders(b []byte, x *Context) []byte {
	if name := c.srv.cfg.serverName; name != "" && !x.hasHeader("Server") {
		b = append(b, "Server: "...)
		b = append(b, name...)
		b = append(b, '\r', '\n')
	}
	if !x.hasHeader("Date") {
		b = appendDate(b)
	}
	return b
}

func (x *Context) hasHeader(key string) bool {
	if x.useMap {
		_, ok := x.hmap[key]
		return ok
	}
	for i := range x.hdrs {
		if equalFoldString(x.hdrs[i].key, key) {
			return true
		}
	}
	return false
}

// closeDecision reports whether the response must say Connection: close,
// as appendConnection decides it.
func (c *conn) closeDecision() bool {
	return c.closeAfter || c.srv.shuttingDown() || c.req.expect && !c.body.sent100 && !c.body.done
}

func (c *conn) appendConnection(b []byte) []byte {
	c.closeAfter = c.closeDecision()
	if c.closeAfter {
		return append(b, "Connection: close\r\n"...)
	}
	if c.req.minor == 0 {
		return append(b, "Connection: keep-alive\r\n"...)
	}
	return b
}

func (c *conn) isHead() bool { return string(c.req.method) == http.MethodHead }

// appendBody queues body after the head. A large body is written straight
// from the handler's buffer with the queued bytes in one writev.
func (c *conn) appendBody(body []byte) {
	if len(body) < writeHighWater || c.nc == nil {
		c.out = append(c.out, body...)
		return
	}
	bufs := net.Buffers{c.out, body}
	c.writeDeadline()
	if _, err := bufs.WriteTo(c.nc); err != nil {
		c.closeAfter = true
		c.readErr = err
	}
	c.out = c.out[:0]
}

func (c *conn) writeDeadline() {
	if d := c.srv.cfg.writeTimeout; d > 0 {
		_ = c.nc.SetWriteDeadline(time.Now().Add(d))
	}
}

// flush writes every queued response in one write.
func (c *conn) flush() error {
	if len(c.out) == 0 {
		return nil
	}
	if c.nc == nil {
		return c.rc.flush(c)
	}
	c.writeDeadline()
	_, err := c.nc.Write(c.out)
	if cap(c.out) > 4*writeHighWater {
		c.out = make([]byte, 0, writeHighWater)
	} else {
		c.out = c.out[:0]
	}
	return err
}

// writeError queues a plain-text error response for a request the server
// rejects before any handler sees it.
func (c *conn) writeError(err error) {
	var pe *parseError
	if !errors.As(err, &pe) {
		pe = &parseError{http.StatusBadRequest, err.Error()}
	}
	c.closeAfter = true
	b := appendStatusLine(c.out, 1, pe.status)
	b = appendDate(b)
	msg := http.StatusText(pe.status) + ": " + pe.msg
	b = append(b, "Content-Type: text/plain; charset=utf-8\r\nConnection: close\r\nContent-Length: "...)
	b = strconv.AppendInt(b, int64(len(msg)), 10)
	b = append(b, "\r\n\r\n"...)
	c.out = append(b, msg...)
}

// readBody reads the request body into p, decoding chunked framing.
func (c *conn) readBody(p []byte) (int, error) {
	b := &c.body
	if b.done {
		return 0, io.EOF
	}
	if b.err != nil {
		return 0, b.err
	}
	if len(p) == 0 {
		return 0, nil
	}
	if c.req.expect && !b.sent100 && c.r == c.w {
		if err := c.send100(); err != nil {
			b.err = err
			return 0, err
		}
	}
	var n int
	var err error
	if b.chunked {
		n, err = c.readChunked(p)
	} else {
		n, err = c.readIdentity(p)
	}
	b.total += int64(n)
	if max := c.srv.cfg.maxBodyBytes; max > 0 && b.total > max {
		b.err = errBodyLimit
		c.closeAfter = true
		return 0, b.err
	}
	if err != nil && err != io.EOF {
		b.err = err
		c.closeAfter = true
	}
	return n, err
}

var errBodyLimit = errors.New("httpengine: request body too large")

func (c *conn) send100() error {
	c.body.sent100 = true
	c.out = append(c.out, "HTTP/1.1 100 Continue\r\n\r\n"...)
	return c.flushNow()
}

// flushNow writes queued output now, detaching from the reactor first,
// since the caller is about to block on the connection.
func (c *conn) flushNow() error {
	if c.nc == nil {
		if err := c.detach(); err != nil {
			return err
		}
	}
	return c.flush()
}

func (c *conn) readIdentity(p []byte) (int, error) {
	b := &c.body
	if c.r == c.w {
		if int64(len(p)) >= 4096 && c.nc != nil {
			n, err := c.nc.Read(p[:min(int64(len(p)), b.remaining)])
			b.remaining -= int64(n)
			if b.remaining == 0 {
				b.done = true
				return n, io.EOF
			}
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return n, err
		}
		if err := c.fillActive(); err != nil {
			return 0, err
		}
	}
	n := copy(p[:min(int64(len(p)), b.remaining)], c.rbuf[c.r:c.w])
	c.r += n
	b.remaining -= int64(n)
	if b.remaining == 0 {
		b.done = true
		return n, io.EOF
	}
	return n, nil
}

// fillActive reads more input while a request is in flight. The head of
// that request may still be referenced from the buffer, so while it is
// there the buffer is replaced rather than compacted in place.
func (c *conn) fillActive() error {
	if c.nc == nil {
		if err := c.detach(); err != nil {
			return err
		}
	}
	if c.readErr != nil {
		return io.ErrUnexpectedEOF
	}
	if c.w == len(c.rbuf) {
		if c.headInBuf {
			nb := make([]byte, max(initialReadBuffer, 2*(c.w-c.r)))
			c.w = copy(nb, c.rbuf[c.r:c.w])
			c.rbuf, c.r = nb, 0
			c.headInBuf = false
		} else {
			c.w = copy(c.rbuf, c.rbuf[c.r:c.w])
			c.r = 0
			if c.w == len(c.rbuf) {
				nb := make([]byte, 2*len(c.rbuf))
				copy(nb, c.rbuf[:c.w])
				c.rbuf = nb
			}
		}
	}
	n, err := c.nc.Read(c.rbuf[c.w:])
	c.w += n
	if n > 0 {
		if err != nil {
			c.readErr = err
		}
		return nil
	}
	if err == io.EOF || err == nil {
		err = io.ErrUnexpectedEOF
	}
	c.readErr = err
	return err
}

const (
	chunkSize = iota
	chunkData
	chunkDataCRLF
	chunkTrailer
)

var errChunk = errors.New("httpengine: malformed chunked encoding")

func (c *conn) readChunked(p []byte) (int, error) {
	b := &c.body
	for {
		switch b.chunkStep {
		case chunkSize:
			line, err := c.readLine()
			if err != nil {
				return 0, err
			}
			size, ok := parseChunkSize(line)
			if !ok {
				return 0, errChunk
			}
			if size == 0 {
				b.chunkStep = chunkTrailer
				continue
			}
			b.remaining = size
			b.chunkStep = chunkData
		case chunkData:
			if c.r == c.w {
				if err := c.fillActive(); err != nil {
					return 0, err
				}
			}
			n := copy(p[:min(int64(len(p)), b.remaining)], c.rbuf[c.r:c.w])
			c.r += n
			b.remaining -= int64(n)
			if b.remaining == 0 {
				b.chunkStep = chunkDataCRLF
			}
			return n, nil
		case chunkDataCRLF:
			line, err := c.readLine()
			if err != nil {
				return 0, err
			}
			if len(line) != 0 {
				return 0, errChunk
			}
			b.chunkStep = chunkSize
		case chunkTrailer:
			line, err := c.readLine()
			if err != nil {
				return 0, err
			}
			if len(line) == 0 {
				b.done = true
				return 0, io.EOF
			}
			if err := c.addTrailer(line); err != nil {
				return 0, err
			}
		}
	}
}

// addTrailer validates a trailer field line as the head's fields are and
// keeps it on the Context.
func (c *conn) addTrailer(line []byte) error {
	i := bytes.IndexByte(line, ':')
	if i <= 0 || !validToken(line[:i]) {
		return errChunk
	}
	value := trimOWS(line[i+1:])
	if !validFieldValue(value) {
		return errChunk
	}
	c.body.trailerBytes += len(line)
	if c.body.trailerBytes > c.srv.cfg.maxHeaderBytes {
		return errChunk
	}
	c.ctx.trailers = append(c.ctx.trailers, kv{key: string(line[:i]), value: string(value)})
	return nil
}

const maxChunkLine = 4096

// readLine returns the next CRLF-terminated line of the body, without the
// CRLF. A bare LF or an overlong line is a framing error.
func (c *conn) readLine() ([]byte, error) {
	for {
		if i := bytes.IndexByte(c.rbuf[c.r:c.w], '\n'); i >= 0 {
			line := c.rbuf[c.r : c.r+i]
			if len(line) == 0 || line[len(line)-1] != '\r' {
				return nil, errChunk
			}
			c.r += i + 1
			return line[:len(line)-1], nil
		}
		if c.w-c.r > maxChunkLine {
			return nil, errChunk
		}
		if err := c.fillActive(); err != nil {
			return nil, err
		}
	}
}

func parseChunkSize(line []byte) (int64, bool) {
	if i := bytes.IndexByte(line, ';'); i >= 0 {
		line = line[:i]
	}
	line = trimOWS(line)
	if len(line) == 0 || len(line) > 15 {
		return 0, false
	}
	var n int64
	for _, ch := range line {
		var d byte
		switch {
		case '0' <= ch && ch <= '9':
			d = ch - '0'
		case 'a' <= ch && ch <= 'f':
			d = ch - 'a' + 10
		case 'A' <= ch && ch <= 'F':
			d = ch - 'A' + 10
		default:
			return 0, false
		}
		n = n<<4 | int64(d)
	}
	return n, true
}

// readWholeBody returns the entire body. A Content-Length body already in
// the buffer is returned in place, without copying.
func (c *conn) readWholeBody() ([]byte, error) {
	b := &c.body
	if b.done {
		return nil, nil
	}
	if !b.chunked && int64(c.w-c.r) >= b.remaining && !(c.req.expect && !b.sent100) {
		body := c.rbuf[c.r : c.r+int(b.remaining)]
		c.r += int(b.remaining)
		b.total += b.remaining
		b.remaining, b.done = 0, true
		return body, nil
	}
	var buf []byte
	if !b.chunked {
		buf = make([]byte, 0, b.remaining)
	}
	for {
		if len(buf) == cap(buf) {
			buf = append(buf, 0)[:len(buf)]
		}
		n, err := c.readBody(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err == io.EOF {
			return buf, nil
		}
		if err != nil {
			return buf, err
		}
	}
}

func (c *conn) finish() {
	if c.hijacked {
		return
	}
	c.state.Store(stateClosed)
	c.srv.untrack(c)
	if c.nc != nil {
		if tcp, ok := c.nc.(*net.TCPConn); ok && c.readErr == nil {
			_ = tcp.CloseWrite()
			_ = c.nc.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			_, _ = io.CopyN(io.Discard, c.nc, 256<<10)
		}
		c.nc.Close()
	}
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
