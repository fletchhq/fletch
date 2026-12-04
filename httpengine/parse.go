package httpengine

import (
	"bytes"
	"net/http"
)

type headerField struct {
	name, value []byte
}

// request is one parsed HTTP/1.x request head. Its slices point into the
// connection's read buffer and stay valid until the request is finished.
type request struct {
	method        []byte
	target        []byte
	path          []byte
	query         []byte
	minor         int
	headers       []headerField
	host          []byte
	contentLength int64
	chunked       bool
	keepAlive     bool
	expect        bool
	upgrade       bool
	connUpgrade   bool
	closeSeen     bool
	headerLen     int
}

func (r *request) reset() {
	clear(r.headers)
	hs := r.headers[:0]
	*r = request{headers: hs, contentLength: -1}
}

func (r *request) header(name string) []byte {
	for i := range r.headers {
		if equalFold(r.headers[i].name, name) {
			return r.headers[i].value
		}
	}
	return nil
}

func (r *request) hasBody() bool { return r.chunked || r.contentLength > 0 }

// parseError is a request the server answers with status and then closes
// the connection on, since its framing cannot be trusted.
type parseError struct {
	status int
	msg    string
}

func (e *parseError) Error() string { return e.msg }

var (
	errBadRequestLine   = &parseError{http.StatusBadRequest, "malformed request line"}
	errBadVersion       = &parseError{http.StatusHTTPVersionNotSupported, "unsupported HTTP version"}
	errBadHeader        = &parseError{http.StatusBadRequest, "malformed header field"}
	errObsFold          = &parseError{http.StatusBadRequest, "obsolete line folding"}
	errBareLF           = &parseError{http.StatusBadRequest, "line not terminated by CRLF"}
	errHeaderTooLarge   = &parseError{http.StatusRequestHeaderFieldsTooLarge, "request header too large"}
	errURITooLong       = &parseError{http.StatusRequestURITooLong, "request target too long"}
	errBadContentLength = &parseError{http.StatusBadRequest, "invalid Content-Length"}
	errDualLength       = &parseError{http.StatusBadRequest, "both Content-Length and Transfer-Encoding"}
	errBadTE            = &parseError{http.StatusNotImplemented, "unsupported Transfer-Encoding"}
	errTE10             = &parseError{http.StatusBadRequest, "Transfer-Encoding in an HTTP/1.0 request"}
	errHost             = &parseError{http.StatusBadRequest, "missing, repeated, or invalid Host"}
	errExpect           = &parseError{http.StatusExpectationFailed, "unsupported expectation"}
	errTooManyHeaders   = &parseError{http.StatusRequestHeaderFieldsTooLarge, "too many header fields"}
)

const maxHeaderFields = 256

// parseRequest parses the request head at the start of buf into req. It
// returns the bytes the head takes, 0 when buf does not yet hold a complete
// head, or an error for a request that must be rejected. Line endings must
// be CRLF; bare CR or LF, obs-fold, and any control byte in a field are
// rejected, as are the framing conflicts request smuggling relies on.
func parseRequest(buf []byte, req *request, maxHeader int) (int, error) {
	req.reset()
	pos := 0
	for len(buf)-pos >= 2 && buf[pos] == '\r' && buf[pos+1] == '\n' {
		pos += 2
	}
	nl := bytes.IndexByte(buf[pos:], '\n')
	if nl < 0 {
		if len(buf)-pos > maxHeader {
			return 0, errURITooLong
		}
		return 0, nil
	}
	if nl > maxHeader {
		return 0, errURITooLong
	}
	line := buf[pos : pos+nl]
	if len(line) == 0 || line[len(line)-1] != '\r' {
		return 0, errBareLF
	}
	if err := parseRequestLine(line[:len(line)-1], req); err != nil {
		return 0, err
	}
	pos += nl + 1
	start := pos
	hostSeen := false
	clSeen := false
	teSeen := false
	for {
		if pos-start > maxHeader {
			return 0, errHeaderTooLarge
		}
		nl := bytes.IndexByte(buf[pos:], '\n')
		if nl < 0 {
			if len(buf)-start > maxHeader {
				return 0, errHeaderTooLarge
			}
			return 0, nil
		}
		line := buf[pos : pos+nl]
		pos += nl + 1
		if len(line) == 0 || line[len(line)-1] != '\r' {
			return 0, errBareLF
		}
		line = line[:len(line)-1]
		if len(line) == 0 {
			break
		}
		if line[0] == ' ' || line[0] == '\t' {
			return 0, errObsFold
		}
		colon := bytes.IndexByte(line, ':')
		if colon <= 0 {
			return 0, errBadHeader
		}
		name := line[:colon]
		if !validToken(name) {
			return 0, errBadHeader
		}
		value := trimOWS(line[colon+1:])
		if !validFieldValue(value) {
			return 0, errBadHeader
		}
		if len(req.headers) >= maxHeaderFields {
			return 0, errTooManyHeaders
		}
		req.headers = append(req.headers, headerField{name, value})
		switch len(name) {
		case 4:
			if equalFold(name, "host") {
				if hostSeen || !validHost(value) {
					return 0, errHost
				}
				hostSeen = true
				req.host = value
			}
		case 6:
			if equalFold(name, "expect") {
				if !equalFold(value, "100-continue") {
					return 0, errExpect
				}
				req.expect = true
			}
		case 7:
			if equalFold(name, "upgrade") {
				req.upgrade = req.upgrade || len(value) > 0
			}
		case 10:
			if equalFold(name, "connection") {
				parseConnection(value, req)
			}
		case 14:
			if equalFold(name, "content-length") {
				n, ok := parseContentLength(value)
				if !ok || clSeen && n != req.contentLength {
					return 0, errBadContentLength
				}
				clSeen = true
				req.contentLength = n
			}
		case 17:
			if equalFold(name, "transfer-encoding") {
				if teSeen || !equalFold(value, "chunked") {
					return 0, errBadTE
				}
				teSeen = true
				req.chunked = true
			}
		}
	}
	if teSeen {
		if req.minor == 0 {
			return 0, errTE10
		}
		if clSeen {
			return 0, errDualLength
		}
	}
	if req.minor == 1 && !hostSeen {
		return 0, errHost
	}
	if !req.upgradeRequested() {
		req.upgrade = false
	}
	req.headerLen = pos
	return pos, nil
}

func (r *request) upgradeRequested() bool { return r.upgrade && r.connUpgrade }

func parseRequestLine(line []byte, req *request) error {
	sp := bytes.IndexByte(line, ' ')
	if sp <= 0 || !validToken(line[:sp]) {
		return errBadRequestLine
	}
	req.method = line[:sp]
	rest := line[sp+1:]
	sp = bytes.IndexByte(rest, ' ')
	if sp <= 0 {
		return errBadRequestLine
	}
	target, proto := rest[:sp], rest[sp+1:]
	for _, c := range target {
		if c <= ' ' || c == 0x7f {
			return errBadRequestLine
		}
	}
	switch string(proto) {
	case "HTTP/1.1":
		req.minor = 1
		req.keepAlive = true
	case "HTTP/1.0":
		req.minor = 0
	default:
		if len(proto) == 8 && string(proto[:5]) == "HTTP/" {
			return errBadVersion
		}
		return errBadRequestLine
	}
	req.target = target
	path := target
	if target[0] != '/' {
		if i := bytes.Index(target, []byte("://")); i > 0 {
			rest := target[i+3:]
			if j := bytes.IndexByte(rest, '/'); j >= 0 {
				path = rest[j:]
			} else if j := bytes.IndexByte(rest, '?'); j >= 0 {
				path = rest[j:]
			} else {
				path = nil
			}
		}
	}
	if q := bytes.IndexByte(path, '?'); q >= 0 {
		req.query = path[q+1:]
		path = path[:q]
	}
	req.path = path
	return nil
}

func parseConnection(v []byte, req *request) {
	for len(v) > 0 {
		var tok []byte
		if i := bytes.IndexByte(v, ','); i >= 0 {
			tok, v = trimOWS(v[:i]), v[i+1:]
		} else {
			tok, v = trimOWS(v), nil
		}
		switch {
		case equalFold(tok, "close"):
			req.keepAlive = false
			req.closeSeen = true
		case equalFold(tok, "keep-alive"):
			if !req.closeSeen {
				req.keepAlive = true
			}
		case equalFold(tok, "upgrade"):
			req.connUpgrade = true
		}
	}
}

func parseContentLength(v []byte) (int64, bool) {
	if len(v) == 0 || len(v) > 18 {
		return 0, false
	}
	var n int64
	for _, c := range v {
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, true
}

func trimOWS(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t') {
		b = b[1:]
	}
	for len(b) > 0 && (b[len(b)-1] == ' ' || b[len(b)-1] == '\t') {
		b = b[:len(b)-1]
	}
	return b
}

// equalFold reports whether b equals the lower-case ASCII string s,
// ignoring ASCII case in b.
func equalFold(b []byte, s string) bool {
	if len(b) != len(s) {
		return false
	}
	for i := 0; i < len(b); i++ {
		c := b[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != lower(s[i]) {
			return false
		}
	}
	return true
}

func lower(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

var tokenTable = func() (t [256]bool) {
	for c := '0'; c <= '9'; c++ {
		t[c] = true
	}
	for c := 'a'; c <= 'z'; c++ {
		t[c] = true
		t[c-'a'+'A'] = true
	}
	for _, c := range "!#$%&'*+-.^_`|~" {
		t[c] = true
	}
	return t
}()

func validToken(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	for _, c := range b {
		if !tokenTable[c] {
			return false
		}
	}
	return true
}

// validFieldValue allows HTAB, SP, visible ASCII, and obs-text: no CR, LF,
// NUL, or other control byte can reach a handler.
func validFieldValue(b []byte) bool {
	for _, c := range b {
		if c < ' ' && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}

func validHost(b []byte) bool {
	for _, c := range b {
		switch {
		case c <= ' ', c == 0x7f, c == '/', c == '\\', c == '"', c == '<', c == '>', c == '{', c == '}', c == '|', c == '^', c == '`':
			return false
		}
	}
	return true
}
