package httpengine

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2/hpack"
)

const (
	h2StreamWindow = 1 << 20
	h2ConnWindow   = 4 << 20
	h2BodyChunk    = 16 << 10
)

// h2Conn is one HTTP/2 connection: a reader goroutine handling frames, a
// goroutine per stream running the handler, and a mutex around the writer.
type h2Conn struct {
	srv  *Server
	c    *conn
	nc   net.Conn
	br   *bufio.Reader
	hdec *hpack.Decoder

	wmu  sync.Mutex
	bw   *bufio.Writer
	henc *hpack.Encoder
	hbuf bytes.Buffer
	wbuf []byte

	flowMu        sync.Mutex
	flowCond      *sync.Cond
	connSend      int64
	peerWindow    int64
	peerFrameSize uint32
	closed        bool

	mu        sync.Mutex
	streams   map[uint32]*h2Stream
	lastID    uint32
	goingAway bool

	recvUnacked atomic.Int64
	maxHeader   uint32
	rbuf        []byte
}

type h2Stream struct {
	hc       *h2Conn
	id       uint32
	ctx      context.Context
	cancel   context.CancelFunc
	body     *h2Body
	declared int64
	received int64
	recvOpen bool
	recvLeft int64

	sendWindow int64
	reset      bool
}

// serveH2 serves the connection as HTTP/2 until it ends. upgrade is the
// request of an h2c Upgrade, answered as stream 1; settings are the
// HTTP2-Settings it carried. A connection from an Upgrade or from TLS
// still has to send the client preface; one with prior knowledge already
// has.
func (c *conn) serveH2(upgrade *http.Request, settings []byte) {
	c.h2 = true
	c.hijacked = true
	c.srv.untrack(c)
	var r io.Reader = c.nc
	if c.r < c.w {
		r = io.MultiReader(bytes.NewReader(bytes.Clone(c.rbuf[c.r:c.w])), c.nc)
		c.r = c.w
	}
	hc := &h2Conn{
		srv:           c.srv,
		c:             c,
		nc:            c.nc,
		br:            bufio.NewReaderSize(r, 16<<10),
		bw:            bufio.NewWriterSize(c.nc, 16<<10),
		connSend:      defaultWindow,
		peerWindow:    defaultWindow,
		peerFrameSize: defaultMaxFrameSize,
		streams:       map[uint32]*h2Stream{},
		maxHeader:     uint32(c.srv.cfg.maxHeaderBytes),
	}
	hc.flowCond = sync.NewCond(&hc.flowMu)
	hc.henc = hpack.NewEncoder(&hc.hbuf)
	hc.hdec = hpack.NewDecoder(4096, nil)
	hc.hdec.SetMaxStringLength(int(hc.maxHeader))
	defer hc.close()
	if !c.srv.trackH2(hc) {
		return
	}
	defer c.srv.untrackH2(hc)
	_ = c.nc.SetDeadline(time.Time{})
	if err := hc.writeSettings(); err != nil {
		return
	}
	if settings != nil {
		if err := hc.applySettings(settings); err != nil {
			return
		}
	}
	if upgrade != nil || c.tlsState != nil {
		if err := hc.readPreface(); err != nil {
			return
		}
	}
	if upgrade != nil {
		hc.lastID = 1
		st := hc.newStream(1, -1)
		st.recvOpen = false
		st.body.closeWith(io.EOF)
		hc.mu.Lock()
		hc.streams[1] = st
		hc.mu.Unlock()
		go hc.runHandler(st, upgrade)
	}
	err := hc.readLoop()
	var ce connError
	switch {
	case errors.As(err, &ce):
		hc.writeGoAway(ce.code)
	case err == nil:
		hc.writeGoAway(errCodeNo)
	}
}

func (hc *h2Conn) readPreface() error {
	buf := make([]byte, len(h2Preface))
	if _, err := io.ReadFull(hc.br, buf); err != nil {
		return err
	}
	if !bytes.Equal(buf, h2Preface) {
		return connError{errCodeProtocol, "bad client preface"}
	}
	return nil
}

func (hc *h2Conn) close() {
	hc.nc.Close()
	hc.flowMu.Lock()
	hc.closed = true
	hc.flowCond.Broadcast()
	hc.flowMu.Unlock()
	hc.mu.Lock()
	for _, st := range hc.streams {
		st.cancel()
		st.body.closeWith(errors.New("http2: connection closed"))
	}
	hc.mu.Unlock()
}

func (s *Server) trackH2(hc *h2Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown() {
		return false
	}
	s.h2conns[hc] = struct{}{}
	return true
}

func (s *Server) untrackH2(hc *h2Conn) {
	s.mu.Lock()
	delete(s.h2conns, hc)
	s.mu.Unlock()
}

// goAway starts a graceful stop: no new streams; the connection closes once
// the open ones finish.
func (hc *h2Conn) goAway() {
	hc.mu.Lock()
	if hc.goingAway {
		hc.mu.Unlock()
		return
	}
	hc.goingAway = true
	n := len(hc.streams)
	hc.mu.Unlock()
	hc.writeGoAway(errCodeNo)
	if n == 0 {
		_ = hc.nc.SetReadDeadline(aLongTimeAgo)
	}
}

func (hc *h2Conn) readLoop() error {
	hdr := make([]byte, frameHeaderLen)
	for {
		hc.mu.Lock()
		idle := len(hc.streams) == 0
		away := hc.goingAway
		hc.mu.Unlock()
		if idle && away {
			return nil
		}
		if d := hc.srv.cfg.idleTimeout; idle && d > 0 {
			_ = hc.nc.SetReadDeadline(time.Now().Add(d))
		} else if idle && hc.srv.cfg.readTimeout > 0 {
			_ = hc.nc.SetReadDeadline(time.Now().Add(hc.srv.cfg.readTimeout))
		} else {
			_ = hc.nc.SetReadDeadline(time.Time{})
		}
		fh, err := readFrameHeader(hc.br, hdr)
		if err != nil {
			if isTimeout(err) {
				return nil
			}
			return err
		}
		if fh.length > defaultMaxFrameSize {
			return connError{errCodeFrameSize, "frame larger than SETTINGS_MAX_FRAME_SIZE"}
		}
		if cap(hc.rbuf) < int(fh.length) {
			hc.rbuf = make([]byte, fh.length)
		}
		payload := hc.rbuf[:fh.length]
		if _, err := io.ReadFull(hc.br, payload); err != nil {
			return err
		}
		if err := hc.handleFrame(fh, payload); err != nil {
			var se streamError
			if errors.As(err, &se) {
				hc.resetStream(se.id, se.code)
				continue
			}
			return err
		}
	}
}

func (hc *h2Conn) handleFrame(fh frameHeader, p []byte) error {
	switch fh.typ {
	case frameData:
		return hc.onData(fh, p)
	case frameHeaders:
		return hc.onHeaders(fh, p)
	case framePriority:
		if fh.streamID == 0 {
			return connError{errCodeProtocol, "PRIORITY on stream 0"}
		}
		if len(p) != 5 {
			return streamError{fh.streamID, errCodeFrameSize}
		}
		if binary.BigEndian.Uint32(p)&(1<<31-1) == fh.streamID {
			return streamError{fh.streamID, errCodeProtocol}
		}
		return nil
	case frameRSTStream:
		return hc.onRSTStream(fh, p)
	case frameSettings:
		return hc.onSettings(fh, p)
	case framePushPromise:
		return connError{errCodeProtocol, "PUSH_PROMISE from a client"}
	case framePing:
		if fh.streamID != 0 {
			return connError{errCodeProtocol, "PING on a stream"}
		}
		if len(p) != 8 {
			return connError{errCodeFrameSize, "PING payload not 8 bytes"}
		}
		if fh.flags&flagAck != 0 {
			return nil
		}
		return hc.writeControl(framePing, flagAck, 0, p)
	case frameGoAway:
		if fh.streamID != 0 {
			return connError{errCodeProtocol, "GOAWAY on a stream"}
		}
		hc.mu.Lock()
		hc.goingAway = true
		hc.mu.Unlock()
		return nil
	case frameWindowUpdate:
		return hc.onWindowUpdate(fh, p)
	case frameContinuation:
		return connError{errCodeProtocol, "CONTINUATION without HEADERS"}
	}
	return nil
}

func (hc *h2Conn) writeSettings() error {
	var p []byte
	for _, s := range [][2]uint32{
		{settingMaxConcurrentStreams, hc.srv.cfg.maxStreams},
		{settingInitialWindowSize, h2StreamWindow},
		{settingMaxFrameSize, defaultMaxFrameSize},
		{settingMaxHeaderListSize, hc.maxHeader},
		{settingEnablePush, 0},
	} {
		p = binary.BigEndian.AppendUint16(p, uint16(s[0]))
		p = binary.BigEndian.AppendUint32(p, s[1])
	}
	hc.wmu.Lock()
	defer hc.wmu.Unlock()
	hc.wbuf = appendFrameHeader(hc.wbuf[:0], len(p), frameSettings, 0, 0)
	hc.wbuf = append(hc.wbuf, p...)
	hc.wbuf = appendFrameHeader(hc.wbuf, 4, frameWindowUpdate, 0, 0)
	hc.wbuf = binary.BigEndian.AppendUint32(hc.wbuf, h2ConnWindow-defaultWindow)
	return hc.writeLocked(hc.wbuf)
}

func (hc *h2Conn) onSettings(fh frameHeader, p []byte) error {
	if fh.streamID != 0 {
		return connError{errCodeProtocol, "SETTINGS on a stream"}
	}
	if fh.flags&flagAck != 0 {
		if len(p) != 0 {
			return connError{errCodeFrameSize, "SETTINGS ACK with a payload"}
		}
		return nil
	}
	if len(p)%6 != 0 {
		return connError{errCodeFrameSize, "SETTINGS payload not a multiple of 6"}
	}
	if err := hc.applySettings(p); err != nil {
		return err
	}
	return hc.writeControl(frameSettings, flagAck, 0, nil)
}

func (hc *h2Conn) applySettings(p []byte) error {
	if len(p)%6 != 0 {
		return connError{errCodeProtocol, "bad HTTP2-Settings"}
	}
	for ; len(p) >= 6; p = p[6:] {
		id, v := binary.BigEndian.Uint16(p), binary.BigEndian.Uint32(p[2:])
		switch id {
		case settingHeaderTableSize:
			hc.wmu.Lock()
			hc.henc.SetMaxDynamicTableSizeLimit(v)
			hc.wmu.Unlock()
		case settingEnablePush:
			if v > 1 {
				return connError{errCodeProtocol, "ENABLE_PUSH not 0 or 1"}
			}
		case settingInitialWindowSize:
			if v > maxWindow {
				return connError{errCodeFlowControl, "INITIAL_WINDOW_SIZE too large"}
			}
			hc.flowMu.Lock()
			delta := int64(v) - hc.peerWindow
			hc.peerWindow = int64(v)
			hc.mu.Lock()
			for _, st := range hc.streams {
				st.sendWindow += delta
				if st.sendWindow > maxWindow {
					hc.mu.Unlock()
					hc.flowMu.Unlock()
					return connError{errCodeFlowControl, "stream window overflow"}
				}
			}
			hc.mu.Unlock()
			hc.flowCond.Broadcast()
			hc.flowMu.Unlock()
		case settingMaxFrameSize:
			if v < defaultMaxFrameSize || v > maxFrameSizeLimit {
				return connError{errCodeProtocol, "MAX_FRAME_SIZE out of range"}
			}
			hc.flowMu.Lock()
			hc.peerFrameSize = v
			hc.flowMu.Unlock()
		}
	}
	return nil
}

func (hc *h2Conn) onWindowUpdate(fh frameHeader, p []byte) error {
	if len(p) != 4 {
		return connError{errCodeFrameSize, "WINDOW_UPDATE payload not 4 bytes"}
	}
	inc := int64(binary.BigEndian.Uint32(p) & (1<<31 - 1))
	hc.flowMu.Lock()
	defer hc.flowMu.Unlock()
	if fh.streamID == 0 {
		if inc == 0 {
			return connError{errCodeProtocol, "WINDOW_UPDATE of 0"}
		}
		hc.connSend += inc
		if hc.connSend > maxWindow {
			return connError{errCodeFlowControl, "connection window overflow"}
		}
		hc.flowCond.Broadcast()
		return nil
	}
	hc.mu.Lock()
	st := hc.streams[fh.streamID]
	idle := fh.streamID > hc.lastID
	hc.mu.Unlock()
	if idle {
		return connError{errCodeProtocol, "WINDOW_UPDATE on an idle stream"}
	}
	if inc == 0 {
		return streamError{fh.streamID, errCodeProtocol}
	}
	if st == nil {
		return nil
	}
	st.sendWindow += inc
	if st.sendWindow > maxWindow {
		return streamError{fh.streamID, errCodeFlowControl}
	}
	hc.flowCond.Broadcast()
	return nil
}

func (hc *h2Conn) onRSTStream(fh frameHeader, p []byte) error {
	if fh.streamID == 0 {
		return connError{errCodeProtocol, "RST_STREAM on stream 0"}
	}
	if len(p) != 4 {
		return connError{errCodeFrameSize, "RST_STREAM payload not 4 bytes"}
	}
	hc.mu.Lock()
	st := hc.streams[fh.streamID]
	idle := fh.streamID > hc.lastID
	hc.mu.Unlock()
	if idle {
		return connError{errCodeProtocol, "RST_STREAM on an idle stream"}
	}
	if st != nil {
		hc.abortStream(st, errors.New("http2: stream reset by the client"))
	}
	return nil
}

// abortStream ends a stream's handler context and wakes anything it waits on.
func (hc *h2Conn) abortStream(st *h2Stream, err error) {
	st.cancel()
	st.body.closeWith(err)
	hc.flowMu.Lock()
	st.reset = true
	hc.flowCond.Broadcast()
	hc.flowMu.Unlock()
}

func (hc *h2Conn) resetStream(id uint32, code h2ErrCode) {
	hc.mu.Lock()
	st := hc.streams[id]
	hc.mu.Unlock()
	if st != nil {
		hc.abortStream(st, errors.New("http2: stream reset"))
	}
	_ = hc.writeControl(frameRSTStream, 0, id, binary.BigEndian.AppendUint32(nil, uint32(code)))
}

func (hc *h2Conn) onData(fh frameHeader, p []byte) error {
	if fh.streamID == 0 {
		return connError{errCodeProtocol, "DATA on stream 0"}
	}
	if hc.recvUnacked.Add(int64(len(p))) > h2ConnWindow {
		return connError{errCodeFlowControl, "connection window exceeded"}
	}
	frameLen := len(p)
	data, ok := stripPadding(p, fh.flags)
	if !ok {
		return connError{errCodeProtocol, "bad padding"}
	}
	hc.mu.Lock()
	st := hc.streams[fh.streamID]
	idle := fh.streamID > hc.lastID
	open := st != nil && st.recvOpen
	overflow := false
	if open {
		st.recvLeft -= int64(frameLen)
		overflow = st.recvLeft < 0
		if fh.flags&flagEndStream != 0 {
			st.recvOpen = false
		}
	}
	hc.mu.Unlock()
	if idle {
		return connError{errCodeProtocol, "DATA on an idle stream"}
	}
	if !open {
		hc.returnConnWindow(frameLen)
		return streamError{fh.streamID, errCodeStreamClosed}
	}
	if overflow {
		return streamError{fh.streamID, errCodeFlowControl}
	}
	st.received += int64(len(data))
	if st.declared >= 0 && st.received > st.declared {
		return streamError{fh.streamID, errCodeProtocol}
	}
	if max := hc.srv.cfg.maxBodyBytes; max > 0 && st.received > max {
		return streamError{fh.streamID, errCodeCancel}
	}
	if pad := frameLen - len(data); pad > 0 {
		hc.returnConnWindow(pad)
		hc.mu.Lock()
		st.recvLeft += int64(pad)
		hc.mu.Unlock()
	}
	if len(data) > 0 {
		st.body.write(data)
	}
	if fh.flags&flagEndStream != 0 {
		if st.declared >= 0 && st.received != st.declared {
			return streamError{fh.streamID, errCodeProtocol}
		}
		st.body.closeWith(io.EOF)
	}
	return nil
}

// returnConnWindow gives n received bytes back to the client's
// connection-level window.
func (hc *h2Conn) returnConnWindow(n int) {
	if n <= 0 {
		return
	}
	hc.recvUnacked.Add(-int64(n))
	hc.wmu.Lock()
	defer hc.wmu.Unlock()
	hc.wbuf = appendFrameHeader(hc.wbuf[:0], 4, frameWindowUpdate, 0, 0)
	hc.wbuf = binary.BigEndian.AppendUint32(hc.wbuf, uint32(n))
	_ = hc.writeLocked(hc.wbuf)
}

func (hc *h2Conn) onHeaders(fh frameHeader, p []byte) error {
	id := fh.streamID
	if id == 0 {
		return connError{errCodeProtocol, "HEADERS on stream 0"}
	}
	p, ok := stripPadding(p, fh.flags)
	if !ok {
		return connError{errCodeProtocol, "bad padding"}
	}
	if fh.flags&flagPriority != 0 {
		if len(p) < 5 {
			return connError{errCodeFrameSize, "short PRIORITY fields"}
		}
		dep := binary.BigEndian.Uint32(p) & (1<<31 - 1)
		p = p[5:]
		if dep == id {
			return streamError{id, errCodeProtocol}
		}
	}
	block := append([]byte(nil), p...)
	flags := fh.flags
	for flags&flagEndHeaders == 0 {
		hdr := make([]byte, frameHeaderLen)
		cf, err := readFrameHeader(hc.br, hdr)
		if err != nil {
			return err
		}
		if cf.typ != frameContinuation || cf.streamID != id {
			return connError{errCodeProtocol, "expected CONTINUATION"}
		}
		if cf.length > defaultMaxFrameSize {
			return connError{errCodeFrameSize, "frame too large"}
		}
		if len(block)+int(cf.length) > int(hc.maxHeader)+4096 {
			return connError{errCodeEnhanceYourCalm, "header block too large"}
		}
		start := len(block)
		block = append(block, make([]byte, cf.length)...)
		if _, err := io.ReadFull(hc.br, block[start:]); err != nil {
			return err
		}
		flags |= cf.flags & flagEndHeaders
	}
	fields, err := hc.hdec.DecodeFull(block)
	if err != nil {
		return connError{errCodeCompression, "HPACK: " + err.Error()}
	}
	endStream := fh.flags&flagEndStream != 0

	hc.mu.Lock()
	st := hc.streams[id]
	if st != nil || id <= hc.lastID {
		hc.mu.Unlock()
		if st == nil {
			return connError{errCodeStreamClosed, "HEADERS on a closed stream"}
		}
		hc.mu.Lock()
		open := st.recvOpen
		st.recvOpen = false
		hc.mu.Unlock()
		if !open || !endStream {
			return streamError{id, errCodeProtocol}
		}
		var trailers []kv
		for _, f := range fields {
			if !validLowerFieldName(f.Name) || !validFieldValue([]byte(f.Value)) {
				return streamError{id, errCodeProtocol}
			}
			trailers = append(trailers, kv{key: f.Name, value: f.Value})
		}
		st.body.endWithTrailers(trailers)
		return nil
	}
	if id%2 == 0 {
		hc.mu.Unlock()
		return connError{errCodeProtocol, "even stream id from a client"}
	}
	hc.lastID = id
	if hc.goingAway {
		hc.mu.Unlock()
		return streamError{id, errCodeRefusedStream}
	}
	if uint32(len(hc.streams)) >= hc.srv.cfg.maxStreams {
		hc.mu.Unlock()
		return streamError{id, errCodeRefusedStream}
	}
	hc.mu.Unlock()

	req, declared, serr := hc.buildRequest(id, fields, endStream)
	if serr != nil {
		return serr
	}
	st = hc.newStream(id, declared)
	if endStream {
		st.recvOpen = false
		st.body.closeWith(io.EOF)
		req.Body = http.NoBody
		req.ContentLength = 0
	} else {
		req.Trailer = declaredTrailers(req.Header)
		delete(req.Header, "Trailer")
		st.body.trailer = req.Trailer
		req.Body = st.body
	}
	hc.mu.Lock()
	hc.streams[id] = st
	hc.mu.Unlock()
	req = req.WithContext(st.ctx)
	go hc.runHandler(st, req)
	return nil
}

func (hc *h2Conn) newStream(id uint32, declared int64) *h2Stream {
	ctx, cancel := context.WithCancel(hc.baseContext())
	hc.flowMu.Lock()
	window := hc.peerWindow
	hc.flowMu.Unlock()
	st := &h2Stream{
		hc: hc, id: id, ctx: ctx, cancel: cancel, declared: declared,
		recvOpen: true, recvLeft: h2StreamWindow, sendWindow: window,
	}
	st.body = &h2Body{st: st}
	st.body.cond = sync.NewCond(&st.body.mu)
	return st
}

func (hc *h2Conn) baseContext() context.Context {
	ctx := context.Background()
	if b := hc.srv.cfg.baseContext; b != nil {
		ctx = context.WithoutCancel(b)
	}
	return context.WithValue(ctx, http.LocalAddrContextKey, hc.c.local)
}

// buildRequest validates the decoded header block of a new stream and makes
// its request, per RFC 9113 section 8.
func (hc *h2Conn) buildRequest(id uint32, fields []hpack.HeaderField, endStream bool) (*http.Request, int64, error) {
	bad := streamError{id, errCodeProtocol}
	var method, path, scheme, authority string
	regular := false
	header := make(http.Header, len(fields))
	var size uint32
	for _, f := range fields {
		size += uint32(len(f.Name) + len(f.Value) + 32)
		if strings.HasPrefix(f.Name, ":") {
			if regular {
				return nil, 0, bad
			}
			var dst *string
			switch f.Name {
			case ":method":
				dst = &method
			case ":path":
				dst = &path
			case ":scheme":
				dst = &scheme
			case ":authority":
				dst = &authority
			default:
				return nil, 0, bad
			}
			if *dst != "" {
				return nil, 0, bad
			}
			*dst = f.Value
			continue
		}
		regular = true
		if !validLowerFieldName(f.Name) || !validFieldValue([]byte(f.Value)) {
			return nil, 0, bad
		}
		switch f.Name {
		case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade":
			return nil, 0, bad
		case "te":
			if f.Value != "trailers" {
				return nil, 0, bad
			}
		}
		key := textproto.CanonicalMIMEHeaderKey(f.Name)
		header[key] = append(header[key], f.Value)
	}
	if size > hc.maxHeader {
		return nil, 0, streamError{id, errCodeRefusedStream}
	}
	if method == "" || (method != http.MethodConnect && (path == "" || scheme == "")) {
		return nil, 0, bad
	}
	if c := header["Cookie"]; len(c) > 1 {
		header["Cookie"] = []string{strings.Join(c, "; ")}
	}
	host := authority
	if host == "" {
		host = header.Get("Host")
	}
	delete(header, "Host")
	declared := int64(-1)
	if v := header.Get("Content-Length"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			return nil, 0, bad
		}
		declared = n
	}
	if !validToken([]byte(method)) {
		return nil, 0, bad
	}
	r, _ := http.NewRequest(method, "/", nil)
	r.Proto, r.ProtoMajor, r.ProtoMinor = "HTTP/2.0", 2, 0
	if method == http.MethodConnect && path == "" {
		r.URL, r.RequestURI = &url.URL{Host: authority}, authority
	} else if r.URL, r.RequestURI = parseTarget(method, path), path; r.URL == nil {
		return nil, 0, bad
	}
	r.Header = header
	r.Host = host
	r.RemoteAddr = hc.c.remoteAddr()
	r.TLS = hc.c.tlsState
	r.ContentLength = declared
	if endStream {
		r.ContentLength = 0
	}
	return r, declared, nil
}

func validLowerFieldName(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !tokenTable[c] || 'A' <= c && c <= 'Z' {
			return false
		}
	}
	return true
}

func (hc *h2Conn) runHandler(st *h2Stream, req *http.Request) {
	w := &h2Writer{st: st, req: req, header: http.Header{}}
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				slog.Error("httpengine: handler panicked", "panic", v, "stack", string(debug.Stack()))
			}
			hc.resetStream(st.id, errCodeInternal)
		} else {
			w.finish()
		}
		hc.endStream(st)
	}()
	if req.Context() != st.ctx {
		req = req.WithContext(st.ctx)
	}
	hc.srv.cfg.handler.ServeHTTP(w, req)
}

// endStream removes a stream whose handler is done. A body the client is
// still sending is cut off with RST_STREAM NO_ERROR, and what it buffered
// goes back to the connection window.
func (hc *h2Conn) endStream(st *h2Stream) {
	st.cancel()
	unread := st.body.closeWith(errBodyClosed)
	hc.mu.Lock()
	delete(hc.streams, st.id)
	open := st.recvOpen
	st.recvOpen = false
	left := len(hc.streams)
	away := hc.goingAway
	hc.mu.Unlock()
	hc.returnConnWindow(unread)
	if open {
		_ = hc.writeControl(frameRSTStream, 0, st.id, binary.BigEndian.AppendUint32(nil, uint32(errCodeNo)))
	}
	if left == 0 && away {
		_ = hc.nc.SetReadDeadline(aLongTimeAgo)
	}
}

func (hc *h2Conn) writeControl(typ, flags uint8, id uint32, p []byte) error {
	hc.wmu.Lock()
	defer hc.wmu.Unlock()
	hc.wbuf = appendFrameHeader(hc.wbuf[:0], len(p), typ, flags, id)
	hc.wbuf = append(hc.wbuf, p...)
	return hc.writeLocked(hc.wbuf)
}

func (hc *h2Conn) writeGoAway(code h2ErrCode) {
	hc.mu.Lock()
	last := hc.lastID
	hc.mu.Unlock()
	p := binary.BigEndian.AppendUint32(nil, last)
	p = binary.BigEndian.AppendUint32(p, uint32(code))
	_ = hc.writeControl(frameGoAway, 0, 0, p)
}

func (hc *h2Conn) writeLocked(b []byte) error {
	if d := hc.srv.cfg.writeTimeout; d > 0 {
		_ = hc.nc.SetWriteDeadline(time.Now().Add(d))
	}
	if _, err := hc.bw.Write(b); err != nil {
		return err
	}
	return hc.bw.Flush()
}

// writeHeaders encodes and sends a header block, split into CONTINUATION
// frames past the peer's frame size.
func (hc *h2Conn) writeHeaders(id uint32, fields []hpack.HeaderField, endStream bool) error {
	hc.wmu.Lock()
	defer hc.wmu.Unlock()
	hc.hbuf.Reset()
	for _, f := range fields {
		_ = hc.henc.WriteField(f)
	}
	block := hc.hbuf.Bytes()
	hc.flowMu.Lock()
	max := int(hc.peerFrameSize)
	hc.flowMu.Unlock()
	b := hc.wbuf[:0]
	typ := uint8(frameHeaders)
	for first := true; first || len(block) > 0; first = false {
		n := min(len(block), max)
		var flags uint8
		if first && endStream {
			flags |= flagEndStream
		}
		if n == len(block) {
			flags |= flagEndHeaders
		}
		b = appendFrameHeader(b, n, typ, flags, id)
		b = append(b, block[:n]...)
		block = block[n:]
		typ = frameContinuation
	}
	hc.wbuf = b
	return hc.writeLocked(b)
}

var errStreamGone = errors.New("http2: stream closed")

// writeData sends p as DATA frames within the flow-control windows,
// waiting for WINDOW_UPDATE when they are spent.
func (hc *h2Conn) writeData(st *h2Stream, p []byte, endStream bool) error {
	for {
		hc.flowMu.Lock()
		for !hc.closed && !st.reset && len(p) > 0 && (hc.connSend <= 0 || st.sendWindow <= 0) {
			hc.flowCond.Wait()
		}
		if hc.closed || st.reset {
			hc.flowMu.Unlock()
			return errStreamGone
		}
		n := min(int64(len(p)), hc.connSend, st.sendWindow, int64(hc.peerFrameSize))
		hc.connSend -= n
		st.sendWindow -= n
		hc.flowMu.Unlock()
		chunk := p[:n]
		p = p[n:]
		var flags uint8
		if endStream && len(p) == 0 {
			flags = flagEndStream
		}
		hc.wmu.Lock()
		hc.wbuf = appendFrameHeader(hc.wbuf[:0], len(chunk), frameData, flags, st.id)
		hc.wbuf = append(hc.wbuf, chunk...)
		err := hc.writeLocked(hc.wbuf)
		hc.wmu.Unlock()
		if err != nil {
			return err
		}
		if len(p) == 0 {
			return nil
		}
	}
}

// h2Body is a stream's request body: DATA frames in, handler reads out.
// Reads give the window back to the client.
type h2Body struct {
	st      *h2Stream
	mu      sync.Mutex
	cond    *sync.Cond
	buf     []byte
	err     error
	unacked int

	// trailers arrive on the frame reader; trailer, the request's Trailer,
	// is filled from them by the handler's Read that sees the end.
	trailers []kv
	trailer  http.Header
}

// endWithTrailers ends the body, keeping the trailer fields of the stream's
// trailing HEADERS for the Read that reaches the end.
func (b *h2Body) endWithTrailers(trailers []kv) {
	b.mu.Lock()
	b.trailers = trailers
	b.mu.Unlock()
	b.closeWith(io.EOF)
}

func (b *h2Body) write(p []byte) {
	b.mu.Lock()
	b.buf = append(b.buf, p...)
	b.cond.Broadcast()
	b.mu.Unlock()
}

// closeWith ends the body with err once its data is read, or at once for
// any err but io.EOF, and returns how many unread bytes it dropped.
func (b *h2Body) closeWith(err error) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	dropped := 0
	if err != io.EOF {
		dropped = len(b.buf)
		b.buf = nil
	}
	if b.err == nil || b.err == io.EOF && err != io.EOF {
		b.err = err
	}
	b.cond.Broadcast()
	return dropped
}

func (b *h2Body) Read(p []byte) (int, error) {
	b.mu.Lock()
	for len(b.buf) == 0 && b.err == nil {
		b.cond.Wait()
	}
	if len(b.buf) == 0 {
		err := b.err
		var trailers []kv
		dst := b.trailer
		if err == io.EOF && dst != nil {
			trailers, b.trailer = b.trailers, nil
		}
		b.mu.Unlock()
		if trailers != nil {
			mergeTrailers(dst, trailers)
		}
		return 0, err
	}
	n := copy(p, b.buf)
	b.buf = b.buf[n:]
	b.unacked += n
	send := 0
	if b.unacked >= h2BodyChunk || len(b.buf) == 0 {
		send, b.unacked = b.unacked, 0
	}
	b.mu.Unlock()
	if send > 0 {
		b.st.hc.windowUpdate(b.st, send)
	}
	return n, nil
}

func (b *h2Body) Close() error {
	b.closeWith(errBodyClosed)
	return nil
}

func (hc *h2Conn) windowUpdate(st *h2Stream, n int) {
	hc.mu.Lock()
	open := st.recvOpen
	if open {
		st.recvLeft += int64(n)
	}
	hc.mu.Unlock()
	hc.recvUnacked.Add(-int64(n))
	hc.wmu.Lock()
	defer hc.wmu.Unlock()
	b := appendFrameHeader(hc.wbuf[:0], 4, frameWindowUpdate, 0, 0)
	b = binary.BigEndian.AppendUint32(b, uint32(n))
	if open {
		b = appendFrameHeader(b, 4, frameWindowUpdate, 0, st.id)
		b = binary.BigEndian.AppendUint32(b, uint32(n))
	}
	hc.wbuf = b
	_ = hc.writeLocked(b)
}

// h2Writer is the http.ResponseWriter of a stream.
type h2Writer struct {
	st          *h2Stream
	req         *http.Request
	header      http.Header
	status      int
	wroteHeader bool
	sentHeader  bool
	buf         []byte
	declared    int64
	written     int64
	done        bool
}

func (w *h2Writer) Header() http.Header { return w.header }

func (w *h2Writer) WriteHeader(code int) {
	if w.wroteHeader || w.done {
		return
	}
	if code < 100 || code > 999 {
		panic("invalid WriteHeader code " + strconv.Itoa(code))
	}
	if code >= 100 && code < 200 {
		fields := []hpack.HeaderField{{Name: ":status", Value: strconv.Itoa(code)}}
		fields = appendFields(fields, w.header)
		_ = w.st.hc.writeHeaders(w.st.id, fields, false)
		return
	}
	w.wroteHeader, w.status, w.declared = true, code, -1
	if v := w.header.Get("Content-Length"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			w.declared = n
		}
	}
}

func (w *h2Writer) Write(p []byte) (int, error) {
	if w.done {
		return 0, errors.New("httpengine: Write after the handler returned")
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !bodyAllowed(w.status) {
		return 0, http.ErrBodyNotAllowed
	}
	w.written += int64(len(p))
	if w.declared >= 0 && w.written > w.declared {
		return 0, http.ErrContentLength
	}
	if w.req.Method == http.MethodHead {
		return len(p), nil
	}
	w.buf = append(w.buf, p...)
	if len(w.buf) >= streamThreshold {
		if err := w.FlushError(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (w *h2Writer) Flush() { _ = w.FlushError() }

func (w *h2Writer) FlushError() error {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if err := w.sendHeader(false, false); err != nil {
		return err
	}
	if len(w.buf) == 0 {
		return nil
	}
	err := w.st.hc.writeData(w.st, w.buf, false)
	w.buf = w.buf[:0]
	return err
}

// sendHeader sends the response HEADERS once. final means the whole body
// is in buf, so a Content-Length can be given.
func (w *h2Writer) sendHeader(final, endStream bool) error {
	if w.sentHeader {
		return nil
	}
	w.sentHeader = true
	h := w.header
	if _, ok := h["Content-Type"]; !ok && bodyAllowed(w.status) && len(w.buf) > 0 {
		h.Set("Content-Type", http.DetectContentType(w.buf[:min(len(w.buf), 512)]))
	}
	fields := []hpack.HeaderField{{Name: ":status", Value: strconv.Itoa(w.status)}}
	if name := w.st.hc.srv.cfg.serverName; name != "" {
		if _, ok := h["Server"]; !ok {
			fields = append(fields, hpack.HeaderField{Name: "server", Value: name})
		}
	}
	if _, ok := h["Date"]; !ok {
		fields = append(fields, hpack.HeaderField{Name: "date", Value: time.Now().UTC().Format(http.TimeFormat)})
	}
	fields = appendFields(fields, h)
	if bodyAllowed(w.status) {
		switch {
		case w.declared >= 0:
			fields = append(fields, hpack.HeaderField{Name: "content-length", Value: strconv.FormatInt(w.declared, 10)})
		case final:
			fields = append(fields, hpack.HeaderField{Name: "content-length", Value: strconv.FormatInt(w.written, 10)})
		}
	}
	return w.st.hc.writeHeaders(w.st.id, fields, endStream)
}

func appendFields(fields []hpack.HeaderField, h http.Header) []hpack.HeaderField {
	for k, vs := range h {
		lk := strings.ToLower(k)
		switch lk {
		case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade", "content-length":
			continue
		}
		if !validHeaderKey(k) {
			continue
		}
		for _, v := range vs {
			v = strings.Map(func(r rune) rune {
				if r == '\r' || r == '\n' {
					return ' '
				}
				return r
			}, v)
			fields = append(fields, hpack.HeaderField{Name: lk, Value: v})
		}
	}
	return fields
}

func (w *h2Writer) finish() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	w.done = true
	body := w.buf
	if !bodyAllowed(w.status) || w.req.Method == http.MethodHead {
		body = nil
	}
	if !w.sentHeader {
		if len(body) == 0 {
			_ = w.sendHeader(true, true)
			return
		}
		if w.sendHeader(true, false) != nil {
			return
		}
	}
	_ = w.st.hc.writeData(w.st, body, true)
}

// tryH2CUpgrade answers an HTTP/1.1 "Upgrade: h2c" request without a body
// with 101 and serves the connection as HTTP/2, the request as stream 1.
// A request with a body, or without valid HTTP2-Settings, stays HTTP/1.1.
func (c *conn) tryH2CUpgrade() bool {
	req := &c.req
	if req.hasBody() || !headerHasToken(req.header("upgrade"), "h2c") {
		return false
	}
	raw := req.header("http2-settings")
	if raw == nil {
		return false
	}
	settings, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(string(raw), "="))
	if err != nil || len(settings)%6 != 0 {
		return false
	}
	if c.nc == nil && c.detach() != nil {
		return false
	}
	x := &c.ctx
	x.reset(c, req)
	hreq := c.buildRequest(x)
	if hreq.URL == nil {
		return false
	}
	hreq.Header.Del("Upgrade")
	hreq.Header.Del("Http2-Settings")
	hreq.Header.Del("Connection")
	c.out = append(c.out, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: h2c\r\n\r\n"...)
	if c.flush() != nil {
		c.closeAfter = true
		return true
	}
	hreq.Proto, hreq.ProtoMajor, hreq.ProtoMinor = "HTTP/2.0", 2, 0
	c.serveH2(hreq, settings)
	return true
}

func headerHasToken(v []byte, tok string) bool {
	for len(v) > 0 {
		var t []byte
		if i := bytes.IndexByte(v, ','); i >= 0 {
			t, v = trimOWS(v[:i]), v[i+1:]
		} else {
			t, v = trimOWS(v), nil
		}
		if equalFold(t, tok) {
			return true
		}
	}
	return false
}
