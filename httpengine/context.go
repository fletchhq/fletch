package httpengine

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"unsafe"
)

// Context is one HTTP/1.x request and its response. The server reuses it
// for the next request on the connection, so a handler must not keep it,
// or any slice it returned, after ServeFast returns. Strings it returns
// (Method, Path, RawQuery) are copies and may be kept.
//
// The response is buffered and sent with a Content-Length once the handler
// returns, together with the other responses of a pipelined batch.
type Context struct {
	c   *conn
	req *request

	method, path, rawQuery, host string

	status int
	ctype  string
	hdrs   []kv
	// hbuf holds the header values SetHeaderBytes copied, for this request.
	hbuf    []byte
	useMap  bool
	hmap    http.Header
	body    []byte
	jsonEnc *json.Encoder

	// direct is set while StartBody has put the response, head and body,
	// in the connection's output: dStart and dBody are where they begin,
	// dLen is where the Content-Length digits go, and dClose is the
	// connection decision the head carries. pending is set between
	// StartBody and EndBody, with the status and Content-Type to restore
	// on AbortBody.
	direct              bool
	dStart, dBody, dLen int
	dClose              bool
	pending             pendingBody
	prevStatus          int
	prevType            string

	keyScratch []string
	trailers   []kv

	rw   responseWriter
	hreq *http.Request
	rctx *reqContext
}

type kv struct {
	key, value string
	// inHbuf marks a value that aliases Context.hbuf.
	inHbuf bool
}

func (x *Context) reset(c *conn, req *request) {
	x.c, x.req = c, req
	x.method, x.path, x.rawQuery, x.host = "", "", "", ""
	x.status, x.ctype = 0, ""
	clear(x.hdrs)
	x.hdrs = x.hdrs[:0]
	x.hbuf = x.hbuf[:0]
	x.useMap = false
	if x.hmap != nil {
		clear(x.hmap)
	}
	if cap(x.body) > maxRetainedBody {
		x.body = nil
	}
	x.body = x.body[:0]
	x.direct, x.pending = false, pendingNone
	x.rw = responseWriter{x: x}
	x.hreq, x.rctx = nil, nil
	if x.trailers != nil {
		clear(x.trailers)
		x.trailers = x.trailers[:0]
	}
}

const maxRetainedBody = 256 << 10

// Method returns the request method.
func (x *Context) Method() string {
	if x.method == "" {
		x.method = internMethod(x.req.method)
	}
	return x.method
}

// Path returns the request path, percent-decoded as URL.Path is.
func (x *Context) Path() string {
	if x.path == "" {
		x.splitTarget()
	}
	return x.path
}

// Host returns the request host as the Host header sent it, or the host of
// an absolute-form request target when there is no Host header, as the
// net/http adapter sets Request.Host. It is "" for an HTTP/1.0 request with
// neither.
func (x *Context) Host() string {
	if x.host == "" {
		if len(x.req.host) > 0 {
			x.host = string(x.req.host)
		} else if len(x.req.target) > 0 && x.req.target[0] != '/' {
			if u := parseTarget(x.Method(), string(x.req.target)); u != nil {
				x.host = u.Host
			}
		}
	}
	return x.host
}

// RawQuery returns the query string, without the '?', still encoded.
func (x *Context) RawQuery() string {
	if x.path == "" {
		x.splitTarget()
	}
	return x.rawQuery
}

// splitTarget copies the path and query out of the read buffer in one
// allocation, so both strings outlive the request safely.
func (x *Context) splitTarget() {
	p, q := x.req.path, x.req.query
	if len(p) == 0 {
		p = slash
	}
	buf := make([]byte, 0, len(p)+len(q))
	buf = append(append(buf, p...), q...)
	s := unsafe.String(unsafe.SliceData(buf), len(buf))
	x.path, x.rawQuery = s[:len(p)], s[len(p):]
	if bytes.IndexByte(p, '%') >= 0 {
		if u, err := url.PathUnescape(x.path); err == nil {
			x.path = u
		}
	}
}

var slash = []byte("/")

// PathBytes is the raw request path, before percent-decoding. It aliases
// the read buffer.
func (x *Context) PathBytes() []byte { return x.req.path }

// QueryBytes returns the raw value of the first query parameter key, or
// nil. It aliases the read buffer and is not percent-decoded.
func (x *Context) QueryBytes(key string) []byte {
	q := x.req.query
	for len(q) > 0 {
		var pair []byte
		if i := bytes.IndexByte(q, '&'); i >= 0 {
			pair, q = q[:i], q[i+1:]
		} else {
			pair, q = q, nil
		}
		k, v := pair, []byte(nil)
		if i := bytes.IndexByte(pair, '='); i >= 0 {
			k, v = pair[:i], pair[i+1:]
		}
		if string(k) == key {
			if v == nil {
				return pair[len(pair):]
			}
			return v
		}
	}
	return nil
}

// Header returns the first value of the request header name, matched
// without regard to case, or nil. It aliases the read buffer.
func (x *Context) Header(name string) []byte {
	for i := range x.req.headers {
		if equalFold(x.req.headers[i].name, name) {
			return x.req.headers[i].value
		}
	}
	return nil
}

// VisitHeaders calls fn for each request header field in order.
func (x *Context) VisitHeaders(fn func(name, value []byte)) {
	for _, h := range x.req.headers {
		fn(h.name, h.value)
	}
}

// Trailer returns the first value of the request trailer field name,
// matched without regard to case, or "". Trailers arrive after the body, so
// it is "" until the body has been read to the end.
func (x *Context) Trailer(name string) string {
	for _, t := range x.trailers {
		if equalFoldString(t.key, name) {
			return t.value
		}
	}
	return ""
}

// Trailers returns the request trailer fields, canonicalized as net/http
// does, once the body has been read to the end; nil if there are none.
func (x *Context) Trailers() http.Header {
	if len(x.trailers) == 0 {
		return nil
	}
	h := make(http.Header, len(x.trailers))
	for _, t := range x.trailers {
		k := textproto.CanonicalMIMEHeaderKey(t.key)
		h[k] = append(h[k], t.value)
	}
	return h
}

// Body returns the whole request body, reading the rest of it from the
// connection when it is not yet buffered. A body over the server's
// MaxBodyBytes is an error. The slice may alias the read buffer: it is
// valid until ServeFast returns.
func (x *Context) Body() ([]byte, error) { return x.c.readWholeBody() }

// Context returns the request context. It is canceled when the handler
// returns, and earlier if the client goes away while something waits on it.
func (x *Context) Context() context.Context { return x.requestContext() }

// SetStatus sets the response status. Default 200.
func (x *Context) SetStatus(code int) {
	x.undirect()
	if x.useMap {
		x.rw.WriteHeader(code)
		return
	}
	x.status = code
}

// SetContentType sets the Content-Type of the response.
func (x *Context) SetContentType(ct string) {
	x.undirect()
	if x.useMap {
		x.hmap.Set("Content-Type", ct)
		return
	}
	x.ctype = ct
}

// SetHeader sets a response header, replacing any value it had.
func (x *Context) SetHeader(key, value string) {
	x.undirect()
	if x.useMap {
		x.hmap.Set(key, value)
		return
	}
	x.setHeader(kv{key: key, value: value})
}

// SetHeaderBytes is SetHeader with the value in bytes, which it copies into
// storage the Context reuses for later requests, so a value built in a
// scratch buffer costs no allocation.
func (x *Context) SetHeaderBytes(key string, value []byte) {
	x.undirect()
	if x.useMap {
		x.hmap.Set(key, string(value))
		return
	}
	start := len(x.hbuf)
	x.hbuf = append(x.hbuf, value...)
	x.setHeader(kv{key: key, value: unsafe.String(unsafe.SliceData(x.hbuf[start:]), len(value)), inHbuf: true})
}

func (x *Context) setHeader(h kv) {
	for i := range x.hdrs {
		if equalFoldString(x.hdrs[i].key, h.key) {
			x.hdrs[i] = h
			return
		}
	}
	x.hdrs = append(x.hdrs, h)
}

// ResponseHeader returns the value of the response header key set so far,
// matched without regard to case, or nil. It aliases the Context's
// storage: it is valid until ServeFast returns and must not be modified.
func (x *Context) ResponseHeader(key string) []byte {
	if x.useMap {
		v := x.hmap.Get(key)
		return unsafe.Slice(unsafe.StringData(v), len(v))
	}
	if equalFoldString(key, "Content-Type") && x.ctype != "" {
		return unsafe.Slice(unsafe.StringData(x.ctype), len(x.ctype))
	}
	for _, h := range x.hdrs {
		if equalFoldString(h.key, key) {
			return unsafe.Slice(unsafe.StringData(h.value), len(h.value))
		}
	}
	return nil
}

// Write appends b to the response body.
func (x *Context) Write(b []byte) (int, error) {
	x.undirect()
	if x.useMap {
		return x.rw.Write(b)
	}
	x.body = append(x.body, b...)
	return len(b), nil
}

// WriteBytes appends b to the response body.
func (x *Context) WriteBytes(b []byte) { _, _ = x.Write(b) }

// WriteString appends s to the response body.
func (x *Context) WriteString(s string) {
	x.undirect()
	if x.useMap {
		_, _ = x.rw.Write(unsafe.Slice(unsafe.StringData(s), len(s)))
		return
	}
	x.body = append(x.body, s...)
}

// WriteJSON encodes v as JSON into the response body and sets the
// Content-Type to application/json unless one is set.
func (x *Context) WriteJSON(v any) error {
	x.undirect()
	if x.jsonEnc == nil {
		x.jsonEnc = json.NewEncoder((*bodyAppender)(x))
	}
	if x.ctype == "" && !x.useMap {
		x.ctype = "application/json"
	} else if x.useMap && x.hmap.Get("Content-Type") == "" {
		x.hmap.Set("Content-Type", "application/json")
	}
	start := len(x.body)
	if err := x.jsonEnc.Encode(v); err != nil {
		x.body = x.body[:start]
		return err
	}
	if n := len(x.body); n > start && x.body[n-1] == '\n' {
		x.body = x.body[:n-1]
	}
	return nil
}

// ResponseBody returns the response body written so far, for a handler that
// builds it in place.
func (x *Context) ResponseBody() []byte {
	if x.direct {
		out := x.c.out
		return out[x.dBody:len(out):len(out)]
	}
	return x.body
}

// SetResponseBody replaces the response body with b, which the Context
// keeps and reuses for later requests.
func (x *Context) SetResponseBody(b []byte) {
	x.undirect()
	x.body = b
}

// StartBody begins a response whose body the caller appends in place: it
// sets the status and Content-Type and returns dst, the buffer to append
// the body to. When the response has no body yet, dst is the connection's
// output itself, after the response head, so the body is never copied.
// Pass dst with the body appended to EndBody, or call AbortBody to leave
// the response as it was, before calling any other method of x; later
// changes to the response still apply.
func (x *Context) StartBody(status int, contentType string) []byte {
	x.undirect()
	x.prevStatus, x.prevType = x.status, x.ctype
	x.status, x.ctype = status, contentType
	if !x.canAppendDirect(status) {
		x.pending = pendingBuffered
		if x.useMap {
			x.pending = pendingMap
			return nil
		}
		x.dBody = len(x.body)
		return x.body
	}
	c := x.c
	x.dStart = len(c.out)
	b := c.appendHead(c.out, x, status)
	b = append(b, "Content-Length: "...)
	x.dLen = len(b)
	b = append(b, lenPlaceholder[:c.lenWidth]...)
	b = append(b, '\r', '\n')
	b = c.appendConnection(b)
	b = append(b, '\r', '\n')
	x.dBody, x.dClose = len(b), c.closeAfter
	x.direct, x.pending = true, pendingDirect
	c.out = b
	return b
}

// EndBody finishes the response StartBody began, with body: the buffer
// StartBody returned, with the body appended.
func (x *Context) EndBody(body []byte) {
	switch x.pending {
	case pendingMap:
		x.pending = pendingNone
		status, ctype := x.status, x.ctype
		x.status, x.ctype = x.prevStatus, x.prevType
		x.SetContentType(ctype)
		x.SetStatus(status)
		_, _ = x.rw.Write(body)
		return
	case pendingBuffered:
		x.pending = pendingNone
		x.body = body
		return
	case pendingNone:
		return
	}
	x.pending = pendingNone
	c := x.c
	width := c.lenWidth
	var digits [20]byte
	n := strconv.AppendInt(digits[:0], int64(len(body)-x.dBody), 10)
	if d := len(n) - width; d != 0 {
		if d > 0 {
			body = append(body, lenPlaceholder[:d]...)
			copy(body[x.dLen+len(n):], body[x.dLen+width:len(body)-d])
		} else {
			copy(body[x.dLen+len(n):], body[x.dLen+width:])
			body = body[:len(body)+d]
		}
		x.dBody += d
		c.lenWidth = len(n)
	}
	copy(body[x.dLen:], n)
	c.out = body
}

// AbortBody gives up the response StartBody began and leaves the response
// as it was before.
func (x *Context) AbortBody() {
	switch x.pending {
	case pendingNone:
		return
	case pendingBuffered:
		x.body = x.body[:x.dBody]
	case pendingDirect:
		x.c.out = x.c.out[:x.dStart]
		x.direct = false
	}
	x.pending = pendingNone
	x.status, x.ctype = x.prevStatus, x.prevType
}

type pendingBody uint8

const (
	pendingNone pendingBody = iota
	pendingDirect
	pendingBuffered
	pendingMap
)

// lenPlaceholder holds the Content-Length digits until the body is known.
const lenPlaceholder = "00000000000000000000"

// canAppendDirect reports whether StartBody can put the response in the
// connection's output now: an HTTP/1.x response with nothing written yet,
// a status with a body, and a request whose body is done, so nothing else
// writes to the connection before the response is finished.
func (x *Context) canAppendDirect(status int) bool {
	c := x.c
	return c != nil && !x.useMap && !x.direct && len(x.body) == 0 && !c.hijacked && !c.h2 &&
		c.body.done && bodyAllowed(status) && !c.isHead()
}

// undirect moves a response StartBody put in the connection's output back
// into the Context, for a change that needs it rebuilt. A body still being
// appended is dropped.
func (x *Context) undirect() {
	if x.pending != pendingNone {
		x.AbortBody()
	}
	if !x.direct {
		return
	}
	c := x.c
	x.body = append(x.body[:0], c.out[x.dBody:]...)
	c.out = c.out[:x.dStart]
	x.direct = false
}

// dropDirect discards a response StartBody put in the connection's output.
func (x *Context) dropDirect() {
	x.pending = pendingNone
	if x.direct {
		x.c.out = x.c.out[:x.dStart]
		x.direct = false
	}
}

// Started reports whether part of the response has gone to the
// connection, through Flush or Hijack on the ResponseWriter. Until then the
// handler can still replace all of it.
func (x *Context) Started() bool { return x.rw.committed || x.c.hijacked }

// ResetResponse discards the status, headers, and body set so far. It does
// nothing once Started.
func (x *Context) ResetResponse() {
	if x.Started() {
		return
	}
	x.dropDirect()
	x.status, x.ctype = 0, ""
	clear(x.hdrs)
	x.hdrs = x.hdrs[:0]
	if x.hmap != nil {
		clear(x.hmap)
	}
	x.useMap = false
	x.body = x.body[:0]
	x.rw = responseWriter{x: x}
}

type bodyAppender Context

func (b *bodyAppender) Write(p []byte) (int, error) {
	x := (*Context)(b)
	x.undirect()
	if x.useMap {
		return x.rw.Write(p)
	}
	x.body = append(x.body, p...)
	return len(p), nil
}

// RemoteAddr returns the client's address.
func (x *Context) RemoteAddr() string { return x.c.remoteAddr() }

// IsTLS reports whether the connection is TLS.
func (x *Context) IsTLS() bool { return x.c.tlsState != nil }

// ResponseWriter returns an http.ResponseWriter for this response, sharing
// its status, headers, and body. Use it to hand the request to net/http
// code; it supports http.Flusher and http.Hijacker.
func (x *Context) ResponseWriter() http.ResponseWriter {
	x.toMap()
	return &x.rw
}

// Request returns the request as an *http.Request, built on first use.
func (x *Context) Request() *http.Request {
	if x.hreq == nil {
		x.hreq = x.c.buildRequest(x)
	}
	return x.hreq
}

func (x *Context) toMap() {
	if x.useMap {
		return
	}
	x.undirect()
	x.useMap = true
	if x.hmap == nil {
		x.hmap = make(http.Header, len(x.hdrs)+2)
	}
	for _, h := range x.hdrs {
		v := h.value
		if h.inHbuf {
			v = strings.Clone(v)
		}
		x.hmap[textproto.CanonicalMIMEHeaderKey(h.key)] = []string{v}
	}
	if x.ctype != "" {
		x.hmap["Content-Type"] = []string{x.ctype}
	}
	clear(x.hdrs)
	x.hdrs, x.ctype = x.hdrs[:0], ""
	if x.status != 0 {
		x.rw.status = x.status
	}
}

func (x *Context) requestContext() *reqContext {
	if x.rctx == nil {
		x.rctx = newReqContext(x.c)
	}
	return x.rctx
}

func internMethod(b []byte) string {
	switch string(b) {
	case "GET":
		return http.MethodGet
	case "POST":
		return http.MethodPost
	case "HEAD":
		return http.MethodHead
	case "PUT":
		return http.MethodPut
	case "DELETE":
		return http.MethodDelete
	case "PATCH":
		return http.MethodPatch
	case "OPTIONS":
		return http.MethodOptions
	}
	return string(b)
}

func equalFoldString(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range len(a) {
		if lower(a[i]) != lower(b[i]) {
			return false
		}
	}
	return true
}

var statusLines [2][600][]byte

func init() {
	for minor := range 2 {
		for code := 100; code < 600; code++ {
			text := http.StatusText(code)
			if text == "" {
				text = "status code " + strconv.Itoa(code)
			}
			statusLines[minor][code] = []byte("HTTP/1." + strconv.Itoa(minor) + " " + strconv.Itoa(code) + " " + text + "\r\n")
		}
	}
}

func appendStatusLine(b []byte, minor, code int) []byte {
	if code >= 100 && code < 600 {
		return append(b, statusLines[minor][code]...)
	}
	b = append(b, "HTTP/1."...)
	b = strconv.AppendInt(b, int64(minor), 10)
	b = append(b, ' ')
	b = strconv.AppendInt(b, int64(code), 10)
	return append(b, " status code\r\n"...)
}

// appendHeaderLine writes "key: value\r\n", turning any CR or LF in the
// value into a space as net/http does, so a handler cannot split the
// response.
func appendHeaderLine(b []byte, key, value string) []byte {
	b = append(b, key...)
	b = append(b, ':', ' ')
	start := len(b)
	b = append(b, value...)
	for i := start; i < len(b); i++ {
		if b[i] == '\r' || b[i] == '\n' {
			b[i] = ' '
		}
	}
	return append(b, '\r', '\n')
}

func validHeaderKey(k string) bool {
	return validToken(unsafe.Slice(unsafe.StringData(k), len(k)))
}

func bodyAllowed(status int) bool {
	return status >= 200 && status != http.StatusNoContent && status != http.StatusNotModified
}
