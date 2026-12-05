//go:build darwin || linux

package httpengine

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const reactorSupported = true

var errReactorUnavailable = errors.New("httpengine: event loop unavailable")

// loop is one event loop: a poller, the listening socket it accepts on, and
// the connections it accepted.
type loop struct {
	srv    *Server
	p      *poller
	lfd    int
	ownLFD bool
	wakeR  int
	wakeW  int

	mu    sync.Mutex
	conns map[int]*conn

	workers handoffPool

	stopped atomic.Bool
}

// handoffIdle is how long a parked handoff goroutine waits for another
// batch before it exits.
const handoffIdle = 10 * time.Second

// handoffPool keeps the goroutines that serve batches off the loop. A busy
// connection goes to a parked one when there is one, else to a new one, so
// a handler that blocks never waits for a free goroutine; a goroutine parks
// again after its batch.
type handoffPool struct {
	mu      sync.Mutex
	idle    []*handoffWorker
	stopped bool
}

type handoffWorker struct {
	next   chan *conn
	parked time.Time
}

// get returns the most recently parked goroutine, or nil.
func (p *handoffPool) get() *handoffWorker {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.idle)
	if n == 0 {
		return nil
	}
	w := p.idle[n-1]
	p.idle[n-1] = nil
	p.idle = p.idle[:n-1]
	return w
}

// park adds w to the idle goroutines and reports whether it should wait for
// another batch; after stop it should exit.
func (p *handoffPool) park(w *handoffWorker, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stopped {
		return false
	}
	w.parked = now
	p.idle = append(p.idle, w)
	return true
}

// expire tells the goroutines parked since before now-handoffIdle to exit.
func (p *handoffPool) expire(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for n < len(p.idle) && now.Sub(p.idle[n].parked) > handoffIdle {
		p.idle[n].next <- nil
		n++
	}
	if n > 0 {
		m := copy(p.idle, p.idle[n:])
		clear(p.idle[m:])
		p.idle = p.idle[:m]
	}
}

// stop tells every parked goroutine to exit, and those still serving to
// exit when they finish.
func (p *handoffPool) stop() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	for _, w := range p.idle {
		w.next <- nil
	}
	p.idle = nil
}

// reactorConn is the loop's part of a connection it serves.
type reactorConn struct {
	loop        *loop
	fd          int
	sa          unix.Sockaddr
	busy        atomic.Bool
	lastActive  atomic.Int64
	headSince   atomic.Int64
	pendingSend bool
	// onLoop is set while the loop goroutine itself serves the connection.
	onLoop bool

	// watch is the request context of a handler running off the loop that
	// asked for Done: the loop cancels it if the client goes away.
	watch atomic.Pointer[reqContext]
}

// watchOnLoop has the loop watch for the client going away while a handler
// that asked for Done runs on another goroutine, so the connection stays
// on the loop and no goroutine blocks reading it. A handler running on the
// loop itself cannot be watched there, so it reports false.
func (c *conn) watchOnLoop(rctx *reqContext) bool {
	rc := c.rc
	if rc == nil || rc.onLoop || !rc.busy.Load() {
		return false
	}
	rc.watch.Store(rctx)
	if rc.loop.p.rearm(rc.fd, false) != nil {
		rc.watch.Store(nil)
		return false
	}
	return true
}

func (c *conn) stopLoopWatch(rctx *reqContext) {
	if rc := c.rc; rc != nil {
		rc.watch.CompareAndSwap(rctx, nil)
	}
}

// checkClient answers a read event on a busy connection that is watched:
// end of input or an error cancels the request; a byte is the next
// request, so the client is still there and the watch ends, as net/http's
// does.
func (l *loop) checkClient(rc *reactorConn, w *reqContext) {
	var b [1]byte
	n, _, err := unix.Recvfrom(rc.fd, b[:], unix.MSG_PEEK)
	switch {
	case err == unix.EAGAIN || err == unix.EINTR:
		_ = l.p.rearm(rc.fd, true)
	case n > 0:
		rc.watch.CompareAndSwap(w, nil)
	default:
		if rc.watch.CompareAndSwap(w, nil) {
			w.cancel(context.Canceled)
		}
	}
}

// serveReactor runs the event loops on ln until shutdown. On Linux, when
// ln came from Listen, each loop gets its own SO_REUSEPORT socket.
func (s *Server) serveReactor(ln *net.TCPListener) error {
	f, err := ln.File()
	if err != nil {
		return errReactorUnavailable
	}
	baseFD, err := unix.Dup(int(f.Fd()))
	f.Close()
	if err != nil {
		return errReactorUnavailable
	}
	unix.CloseOnExec(baseFD)
	_ = unix.SetNonblock(baseFD, true)
	fds := []int{baseFD}
	if reusePortBalances {
		if v, err := unix.GetsockoptInt(baseFD, unix.SOL_SOCKET, unix.SO_REUSEPORT); err == nil && v == 1 {
			for i := 1; i < s.cfg.workers; i++ {
				fd, err := reusePortSibling(ln.Addr().(*net.TCPAddr))
				if err != nil {
					break
				}
				fds = append(fds, fd)
			}
		}
	}
	loops := make([]*loop, s.cfg.workers)
	for i := range loops {
		l, err := s.newLoop(fds[i%len(fds)], i < len(fds))
		if err != nil {
			for _, l := range loops[:i] {
				l.closeResources()
			}
			for _, fd := range fds {
				unix.Close(fd)
			}
			return errReactorUnavailable
		}
		loops[i] = l
	}
	s.mu.Lock()
	if s.shuttingDown() {
		s.mu.Unlock()
		for _, l := range loops {
			l.closeResources()
		}
		return ErrServerClosed
	}
	s.loops = append(s.loops, loops...)
	s.mu.Unlock()
	var wg sync.WaitGroup
	for _, l := range loops {
		wg.Add(1)
		go func() {
			defer wg.Done()
			l.run()
		}()
	}
	wg.Wait()
	for _, l := range loops {
		if !l.ownLFD {
			continue
		}
		unix.Close(l.lfd)
	}
	return ErrServerClosed
}

func reusePortSibling(addr *net.TCPAddr) (int, error) {
	domain := unix.AF_INET
	var sa unix.Sockaddr
	if ip4 := addr.IP.To4(); ip4 != nil {
		s4 := &unix.SockaddrInet4{Port: addr.Port}
		copy(s4.Addr[:], ip4)
		sa = s4
	} else {
		domain = unix.AF_INET6
		s6 := &unix.SockaddrInet6{Port: addr.Port}
		copy(s6.Addr[:], addr.IP.To16())
		sa = s6
	}
	fd, err := unix.Socket(domain, unix.SOCK_STREAM, 0)
	if err != nil {
		return -1, err
	}
	unix.CloseOnExec(fd)
	for _, opt := range []int{unix.SO_REUSEADDR, unix.SO_REUSEPORT} {
		if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, opt, 1); err != nil {
			unix.Close(fd)
			return -1, err
		}
	}
	if err := unix.Bind(fd, sa); err != nil {
		unix.Close(fd)
		return -1, err
	}
	if err := unix.Listen(fd, 4096); err != nil {
		unix.Close(fd)
		return -1, err
	}
	_ = unix.SetNonblock(fd, true)
	return fd, nil
}

func (s *Server) newLoop(lfd int, own bool) (*loop, error) {
	p, err := newPoller()
	if err != nil {
		return nil, err
	}
	var pipe [2]int
	if err := unix.Pipe(pipe[:]); err != nil {
		p.close()
		return nil, err
	}
	for _, fd := range pipe {
		unix.CloseOnExec(fd)
		_ = unix.SetNonblock(fd, true)
	}
	l := &loop{srv: s, p: p, lfd: lfd, ownLFD: own, wakeR: pipe[0], wakeW: pipe[1], conns: map[int]*conn{}}
	if err := p.addListener(lfd); err != nil {
		l.closeResources()
		return nil, err
	}
	if err := p.addListener(l.wakeR); err != nil {
		l.closeResources()
		return nil, err
	}
	return l, nil
}

func (l *loop) closeResources() {
	l.p.close()
	unix.Close(l.wakeR)
	unix.Close(l.wakeW)
}

func (l *loop) wake() {
	_, _ = unix.Write(l.wakeW, []byte{0})
}

func (s *Server) loopsIdleLocked() bool {
	for _, l := range s.loops {
		if !l.stopped.Load() {
			return false
		}
	}
	return true
}

func (l *loop) run() {
	defer l.stopped.Store(true)
	defer l.closeResources()
	defer l.workers.stop()
	events := make([]pollEvent, 0, 256)
	var drain [64]byte
	listening := true
	lastSweep := time.Now()
	for {
		if l.srv.shuttingDown() {
			if listening {
				l.p.remove(l.lfd)
				listening = false
			}
			if l.closeIdle() {
				return
			}
		}
		timeout := 1000
		if l.srv.shuttingDown() {
			timeout = 20
		}
		var err error
		events, err = l.p.wait(events[:0], timeout)
		if err != nil {
			slog.Error("httpengine: event loop failed", "error", err)
			l.closeAll()
			return
		}
		now := time.Now()
		if now.Sub(lastSweep) >= time.Second {
			lastSweep = now
			l.sweep(now)
			l.workers.expire(now)
		}
		for _, ev := range events {
			switch ev.fd {
			case l.wakeR:
				for {
					if n, _ := unix.Read(l.wakeR, drain[:]); n <= 0 {
						break
					}
				}
			case l.lfd:
				if listening {
					l.accept(now)
				}
			default:
				l.mu.Lock()
				c := l.conns[ev.fd]
				l.mu.Unlock()
				if c == nil {
					continue
				}
				if ev.write {
					l.onWritable(c)
				} else {
					l.onReadable(c, now)
				}
			}
		}
	}
}

func (l *loop) accept(now time.Time) {
	for range 64 {
		fd, sa, err := acceptConn(l.lfd)
		if err != nil {
			if err == unix.EMFILE || err == unix.ENFILE {
				slog.Warn("httpengine: accept: out of file descriptors")
			}
			return
		}
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_TCP, unix.TCP_NODELAY, 1)
		c := newConn(l.srv, nil)
		c.rc = &reactorConn{loop: l, fd: fd, sa: sa}
		c.rc.lastActive.Store(now.UnixNano())
		if !l.srv.track(c) {
			unix.Close(fd)
			continue
		}
		l.mu.Lock()
		l.conns[fd] = c
		l.mu.Unlock()
		if err := l.p.addConn(fd); err != nil {
			l.closeConn(c)
		}
	}
}

func (l *loop) onReadable(c *conn, now time.Time) {
	rc := c.rc
	if rc.busy.Load() {
		if w := rc.watch.Load(); w != nil {
			l.checkClient(rc, w)
		}
		return
	}
	if c.r == c.w {
		c.r, c.w = 0, 0
	} else if c.w == len(c.rbuf) {
		if !c.makeRoom() {
			l.closeConn(c)
			return
		}
	}
	idle := c.r == c.w
	if idle && !c.state.CompareAndSwap(stateIdle, stateActive) && !c.state.CompareAndSwap(stateNew, stateActive) {
		l.closeConn(c)
		return
	}
	n, err := unix.Read(rc.fd, c.rbuf[c.w:])
	if n <= 0 {
		if err == unix.EAGAIN || err == unix.EINTR {
			c.state.Store(stateIdle)
			_ = l.p.rearm(rc.fd, true)
			return
		}
		l.closeConn(c)
		return
	}
	c.w += n
	rc.lastActive.Store(now.UnixNano())
	if idle {
		rc.headSince.Store(now.UnixNano())
	}
	l.dispatch(c)
}

// dispatch serves the buffered requests of c: on the loop when every
// request may run there or an InlineHandler decides per request, else on
// another goroutine.
func (l *loop) dispatch(c *conn) {
	if l.srv.cfg.inline || l.srv.inl != nil {
		l.serveBatch(c, true)
		return
	}
	c.rc.busy.Store(true)
	l.handoff(c)
}

// handoff serves c's batch on a parked handoff goroutine, or a new one.
func (l *loop) handoff(c *conn) {
	if w := l.workers.get(); w != nil {
		w.next <- c
		return
	}
	go l.serveHandoffs(c)
}

func (l *loop) serveHandoffs(c *conn) {
	w := &handoffWorker{next: make(chan *conn, 1)}
	for c != nil {
		l.serveBatch(c, false)
		if !l.workers.park(w, time.Now()) {
			return
		}
		c = <-w.next
	}
}

// serveBatch serves the buffered requests and writes their responses. On
// the loop (inline) a connection that detaches moves to a new goroutine; on
// a handoff goroutine it keeps that goroutine. On the loop, with an
// InlineHandler, the batch moves to a handoff goroutine at the first
// request the handler does not take inline.
func (l *loop) serveBatch(c *conn, onLoop bool) {
	before := c.served
	c.rc.onLoop = onLoop
	var inl InlineHandler
	if onLoop && !l.srv.cfg.inline {
		inl = l.srv.inl
	}
	moved := c.reactorServe(inl)
	if c.rc != nil {
		c.rc.onLoop = false
	}
	if moved {
		c.rc.busy.Store(true)
		l.handoff(c)
		return
	}
	if c.nc != nil {
		if onLoop {
			go c.serve()
		} else {
			c.serve()
		}
		return
	}
	rc := c.rc
	err := rc.flush(c)
	switch {
	case err == errWouldBlock:
		rc.pendingSend = true
		rc.busy.Store(true)
		if l.p.watchWrite(rc.fd) != nil {
			l.closeConn(c)
		}
	case err != nil || c.closeAfter:
		l.closeConn(c)
	default:
		if c.r == c.w {
			c.state.Store(stateIdle)
			rc.headSince.Store(0)
		} else if c.served != before {
			rc.headSince.Store(time.Now().UnixNano())
		}
		rc.busy.Store(false)
		if l.p.rearm(rc.fd, onLoop) != nil {
			l.closeConn(c)
		}
	}
}

var errWouldBlock = errors.New("httpengine: write would block")

// flush writes queued output without blocking; what the socket does not
// take stays queued and errWouldBlock is returned.
func (rc *reactorConn) flush(c *conn) error {
	out := c.out
	for len(out) > 0 {
		n, err := unix.Write(rc.fd, out)
		if n > 0 {
			out = out[n:]
		}
		if err != nil {
			if err == unix.EAGAIN {
				c.out = c.out[:copy(c.out, out)]
				return errWouldBlock
			}
			if err == unix.EINTR {
				continue
			}
			c.out = c.out[:0]
			return err
		}
	}
	if cap(c.out) > 4*writeHighWater {
		c.out = make([]byte, 0, writeHighWater)
	} else {
		c.out = c.out[:0]
	}
	return nil
}

func (l *loop) onWritable(c *conn) {
	rc := c.rc
	if !rc.pendingSend {
		return
	}
	switch err := rc.flush(c); {
	case err == errWouldBlock:
		if l.p.watchWrite(rc.fd) != nil {
			l.closeConn(c)
		}
	case err != nil || c.closeAfter:
		l.closeConn(c)
	default:
		rc.pendingSend = false
		if c.r == c.w {
			c.state.Store(stateIdle)
		}
		if c.r < c.w {
			l.dispatch(c)
			return
		}
		rc.busy.Store(false)
		if l.p.rearm(rc.fd, true) != nil {
			l.closeConn(c)
		}
	}
}

// reactorServe serves the buffered requests the loop can finish without
// blocking. It stops at, and leaves unconsumed, the first request that
// needs more: a body not yet buffered, 100-continue, an Upgrade, HTTP/2, or
// the net/http handler. Those detach the connection, so serve continues
// with that request on a goroutine. With inl set it also stops at the first
// request inl does not take inline, leaving it unconsumed, and reports true.
func (c *conn) reactorServe(inl InlineHandler) (handoff bool) {
	for c.r < c.w && !c.closeAfter && c.nc == nil {
		data := c.rbuf[c.r:c.w]
		if c.served == 0 && data[0] == 'P' && c.srv.cfg.h2c {
			if len(data) < len(h2Preface) && string(h2Preface[:len(data)]) == string(data) {
				return
			}
			if len(data) >= len(h2Preface) && string(data[:len(h2Preface)]) == string(h2Preface) {
				c.detachOrClose()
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
		req := &c.req
		if buffered := int64(len(data) - n); req.contentLength > buffered {
			if req.contentLength <= maxInlineBody && !req.expect {
				return
			}
			c.detachOrClose()
			return
		}
		if req.expect || req.upgrade || req.chunked {
			c.detachOrClose()
			return
		}
		start := c.r
		c.r += n
		c.headInBuf = true
		if perr := c.startBody(); perr != nil {
			c.writeError(perr)
			return
		}
		keepAlive := req.keepAlive && !c.srv.shuttingDown()
		c.closeAfter = !keepAlive
		x := &c.ctx
		x.reset(c, req)
		if inl != nil && !inl.InlineFast(x) {
			c.r = start
			c.headInBuf = false
			c.closeAfter = false
			return true
		}
		if !c.runFast(x) {
			c.r = start
			c.headInBuf = false
			c.closeAfter = false
			c.detachOrClose()
			return
		}
		c.headInBuf = false
		c.served++
		if c.hijacked {
			return
		}
	}
	return false
}

func (c *conn) detachOrClose() {
	if err := c.detach(); err != nil {
		c.closeAfter = true
	}
}

// detach moves the connection from its event loop to a net.Conn, for a
// goroutine to serve with blocking I/O.
func (c *conn) detach() error {
	rc := c.rc
	if rc == nil {
		return errors.New("httpengine: connection is not on an event loop")
	}
	l := rc.loop
	l.p.remove(rc.fd)
	l.mu.Lock()
	delete(l.conns, rc.fd)
	l.mu.Unlock()
	f := os.NewFile(uintptr(rc.fd), "")
	nc, err := net.FileConn(f)
	f.Close()
	if err != nil {
		l.srv.untrack(c)
		return err
	}
	c.remote = c.remoteAddr()
	c.nc, c.local = nc, nc.LocalAddr()
	c.rc = nil
	l.srv.mu.Lock()
	c.closeNC, c.closeLoop = nc, nil
	l.srv.mu.Unlock()
	if w := rc.watch.Swap(nil); w != nil {
		w.resumeWatch()
	}
	return nil
}

func (l *loop) closeConn(c *conn) {
	rc := c.rc
	if rc == nil {
		return
	}
	l.p.remove(rc.fd)
	l.mu.Lock()
	delete(l.conns, rc.fd)
	l.mu.Unlock()
	unix.Close(rc.fd)
	c.rc = nil
	c.state.Store(stateClosed)
	l.srv.untrack(c)
}

// sweep closes connections past their idle or read timeout.
func (l *loop) sweep(now time.Time) {
	cfg := &l.srv.cfg
	idleLimit := cfg.idleTimeout
	if idleLimit <= 0 {
		idleLimit = cfg.readTimeout
	}
	headLimit := cfg.headerTimeout
	if idleLimit <= 0 && headLimit <= 0 {
		return
	}
	for _, c := range l.snapshot() {
		rc := c.rc
		if rc == nil || rc.busy.Load() {
			continue
		}
		if c.r == c.w {
			if idleLimit > 0 && now.Sub(time.Unix(0, rc.lastActive.Load())) > idleLimit {
				l.closeConn(c)
			}
		} else if since := rc.headSince.Load(); headLimit > 0 && since != 0 && now.Sub(time.Unix(0, since)) > headLimit {
			l.closeConn(c)
		}
	}
}

func (l *loop) snapshot() []*conn {
	l.mu.Lock()
	defer l.mu.Unlock()
	cs := make([]*conn, 0, len(l.conns))
	for _, c := range l.conns {
		cs = append(cs, c)
	}
	return cs
}

// closeIdle closes the loop's connections that wait for a request and
// reports whether it has none left.
func (l *loop) closeIdle() bool {
	for _, c := range l.snapshot() {
		if c.rc != nil && !c.rc.busy.Load() && c.r == c.w {
			if c.state.Load() != stateActive {
				l.closeConn(c)
			}
		}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.conns) == 0
}

func (l *loop) closeAll() {
	for _, c := range l.snapshot() {
		if c.rc != nil && !c.rc.busy.Load() {
			l.closeConn(c)
		}
	}
}

func (rc *reactorConn) remoteString() string {
	switch sa := rc.sa.(type) {
	case *unix.SockaddrInet4:
		return (&net.TCPAddr{IP: net.IP(sa.Addr[:]), Port: sa.Port}).String()
	case *unix.SockaddrInet6:
		return (&net.TCPAddr{IP: net.IP(sa.Addr[:]), Port: sa.Port}).String()
	}
	return ""
}
