// Package httpengine is an HTTP/1.1 and HTTP/2 server for net/http
// handlers, with a second, allocation-free path for handlers written
// against its own Context.
//
// HTTP/1.1 requests that arrive together (pipelined) are parsed and served
// in order from one read, and their responses leave in one write. On Linux
// and macOS, connections that only reach the FastHandler are served by
// epoll or kqueue event loops; a connection that needs blocking I/O (a
// streaming body, Flush, Hijack, HTTP/2, a net/http handler) moves to a
// goroutine of its own, the driver used everywhere else. HTTP/2 is served
// over TLS (ALPN "h2") and in cleartext (h2c, by prior knowledge or by
// Upgrade).
package httpengine

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// ErrServerClosed is returned by Serve after Shutdown or Close; it is
// http.ErrServerClosed, so code written for net/http matches it.
var ErrServerClosed = http.ErrServerClosed

// FastHandler serves a request on its Context, without net/http types. It
// returns false, having read and written nothing, to pass the request to
// the server's http.Handler instead.
type FastHandler interface {
	ServeFast(x *Context) bool
}

// FastHandlerFunc adapts a function to FastHandler.
type FastHandlerFunc func(x *Context) bool

// ServeFast calls f(x).
func (f FastHandlerFunc) ServeFast(x *Context) bool { return f(x) }

// InlineHandler is a FastHandler that knows which requests it serves
// without blocking. On an event loop, unless WithInlineDispatch is on, the
// loop asks InlineFast about each request it parses and serves the ones it
// accepts itself; the first one it refuses, and the rest of the batch after
// it, go to another goroutine as they would without InlineFast.
type InlineHandler interface {
	FastHandler
	// InlineFast reports whether ServeFast serves x without waiting on
	// I/O, locks, or anything else that can block. It must not read or
	// write the response.
	InlineFast(x *Context) bool
}

// Option configures a Server.
type Option func(*config)

type config struct {
	handler        http.Handler
	fast           FastHandler
	serverName     string
	maxHeaderBytes int
	maxBodyBytes   int64
	readTimeout    time.Duration
	headerTimeout  time.Duration
	writeTimeout   time.Duration
	idleTimeout    time.Duration
	tlsConfig      *tls.Config
	http2          bool
	h2c            bool
	maxStreams     uint32
	reactor        bool
	workers        int
	inline         bool
	baseContext    context.Context
}

// WithHandler sets the net/http handler. Default: http.NotFoundHandler.
func WithHandler(h http.Handler) Option { return func(c *config) { c.handler = h } }

// WithFastHandler sets the handler that sees each HTTP/1.x request first.
func WithFastHandler(h FastHandler) Option { return func(c *config) { c.fast = h } }

// WithServerName sets the Server header of every response that does not
// set its own. Default: none.
func WithServerName(name string) Option { return func(c *config) { c.serverName = name } }

// WithMaxHeaderBytes caps the request line plus header fields. Default
// 1 MiB, as net/http.
func WithMaxHeaderBytes(n int) Option { return func(c *config) { c.maxHeaderBytes = n } }

// WithMaxBodyBytes caps a request body; a larger declared body gets 413
// before any handler runs, a larger chunked one fails the body read.
// Default 0: no limit, as net/http.
func WithMaxBodyBytes(n int64) Option { return func(c *config) { c.maxBodyBytes = n } }

// WithReadTimeout bounds reading one request, head and body. Default none.
func WithReadTimeout(d time.Duration) Option { return func(c *config) { c.readTimeout = d } }

// WithReadHeaderTimeout bounds reading one request head, counted from its
// first byte. Default: the read timeout.
func WithReadHeaderTimeout(d time.Duration) Option { return func(c *config) { c.headerTimeout = d } }

// WithWriteTimeout bounds each write of a response. Default none.
func WithWriteTimeout(d time.Duration) Option { return func(c *config) { c.writeTimeout = d } }

// WithIdleTimeout bounds the wait for the next request on a kept-alive
// connection. Default: the read timeout.
func WithIdleTimeout(d time.Duration) Option { return func(c *config) { c.idleTimeout = d } }

// WithTLSConfig serves TLS with cfg. "h2" and "http/1.1" are added to its
// NextProtos for ALPN unless HTTP/2 is off.
func WithTLSConfig(cfg *tls.Config) Option { return func(c *config) { c.tlsConfig = cfg } }

// WithHTTP2 turns HTTP/2 (TLS ALPN and h2c) on or off. Default on.
func WithHTTP2(on bool) Option { return func(c *config) { c.http2 = on } }

// WithH2C turns cleartext HTTP/2 on or off: prior knowledge and the
// HTTP/1.1 Upgrade. Default on, when HTTP/2 is on.
func WithH2C(on bool) Option { return func(c *config) { c.h2c = on } }

// WithMaxConcurrentStreams sets SETTINGS_MAX_CONCURRENT_STREAMS. Default 250.
func WithMaxConcurrentStreams(n uint32) Option { return func(c *config) { c.maxStreams = n } }

// WithReactor turns the epoll/kqueue event loops on or off. They are used
// only on Linux and macOS, for cleartext listeners, with a FastHandler.
// Default on.
func WithReactor(on bool) Option { return func(c *config) { c.reactor = on } }

// WithWorkers sets the number of event loops. Default GOMAXPROCS.
func WithWorkers(n int) Option { return func(c *config) { c.workers = n } }

// WithInlineDispatch runs the FastHandler on the event loop itself instead
// of on a goroutine per busy connection. It is faster for handlers that
// never block, and stalls every connection of the loop while one does:
// use it only when no FastHandler route waits on I/O. An InlineHandler gets
// the same speed for the requests it names, with blocking ones kept off
// the loop.
func WithInlineDispatch(on bool) Option { return func(c *config) { c.inline = on } }

// WithBaseContext sets the context whose values every request context
// carries. Its cancellation is not propagated.
func WithBaseContext(ctx context.Context) Option { return func(c *config) { c.baseContext = ctx } }

// Server serves HTTP/1.1 and HTTP/2.
type Server struct {
	cfg config
	// inl is cfg.fast when it is an InlineHandler and the loops do not
	// already run every request inline.
	inl InlineHandler

	mu         sync.Mutex
	listeners  map[*net.Listener]struct{}
	conns      map[*conn]struct{}
	h2conns    map[*h2Conn]struct{}
	loops      []*loop
	onShutdown []func()
	inShutdown atomic.Bool
	serving    sync.WaitGroup
}

// New returns a Server configured by opts.
func New(opts ...Option) *Server {
	cfg := config{
		maxHeaderBytes: http.DefaultMaxHeaderBytes,
		http2:          true,
		h2c:            true,
		maxStreams:     250,
		reactor:        true,
	}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.handler == nil {
		cfg.handler = http.NotFoundHandler()
	}
	if cfg.maxHeaderBytes <= 0 {
		cfg.maxHeaderBytes = http.DefaultMaxHeaderBytes
	}
	if cfg.maxStreams == 0 {
		cfg.maxStreams = 250
	}
	if cfg.workers <= 0 {
		cfg.workers = runtime.GOMAXPROCS(0)
	}
	if !cfg.http2 {
		cfg.h2c = false
	}
	if cfg.headerTimeout <= 0 {
		cfg.headerTimeout = cfg.readTimeout
	}
	s := &Server{
		cfg:       cfg,
		listeners: map[*net.Listener]struct{}{},
		conns:     map[*conn]struct{}{},
		h2conns:   map[*h2Conn]struct{}{},
	}
	if ih, ok := cfg.fast.(InlineHandler); ok && !cfg.inline {
		s.inl = ih
	}
	return s
}

func (s *Server) shuttingDown() bool { return s.inShutdown.Load() }

// ListenAndServe listens on the TCP address addr with Listen and serves.
func (s *Server) ListenAndServe(addr string) error {
	if s.shuttingDown() {
		return ErrServerClosed
	}
	ln, err := Listen("tcp", addr)
	if err != nil {
		return err
	}
	return s.Serve(ln)
}

// Serve accepts connections on ln until Shutdown or Close, and closes ln.
// It returns ErrServerClosed after either.
func (s *Server) Serve(ln net.Listener) error {
	if s.cfg.tlsConfig != nil {
		cfg := s.cfg.tlsConfig.Clone()
		if s.cfg.http2 && !slices.Contains(cfg.NextProtos, "h2") {
			cfg.NextProtos = append([]string{"h2"}, cfg.NextProtos...)
		}
		if !slices.Contains(cfg.NextProtos, "http/1.1") {
			cfg.NextProtos = append(cfg.NextProtos, "http/1.1")
		}
		ln = tls.NewListener(ln, cfg)
	}
	if !s.trackListener(&ln, true) {
		ln.Close()
		return ErrServerClosed
	}
	defer s.trackListener(&ln, false)
	s.serving.Add(1)
	defer s.serving.Done()
	startDateClock()
	defer stopDateClock()
	if s.cfg.reactor && s.cfg.fast != nil && reactorSupported {
		if tl, ok := ln.(*net.TCPListener); ok {
			err := s.serveReactor(tl)
			if s.shuttingDown() {
				return ErrServerClosed
			}
			if !errors.Is(err, errReactorUnavailable) {
				return err
			}
		}
	}
	var delay time.Duration
	for {
		nc, err := ln.Accept()
		if err != nil {
			if s.shuttingDown() {
				return ErrServerClosed
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() || errors.Is(err, errTooManyFiles) {
				delay = min(max(2*delay, 5*time.Millisecond), time.Second)
				time.Sleep(delay)
				continue
			}
			return err
		}
		delay = 0
		c := newConn(s, nc)
		if !s.track(c) {
			nc.Close()
			continue
		}
		go c.serve()
	}
}

func (s *Server) trackListener(ln *net.Listener, add bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if add {
		if s.shuttingDown() {
			return false
		}
		s.listeners[ln] = struct{}{}
	} else {
		delete(s.listeners, ln)
	}
	return true
}

func (s *Server) track(c *conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shuttingDown() {
		return false
	}
	c.closeNC = c.nc
	if c.rc != nil {
		c.closeLoop = c.rc.loop
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *Server) untrack(c *conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
}

// RegisterOnShutdown registers f to run, in its own goroutine, when
// Shutdown starts: the place to tell hijacked and streaming connections to
// wind down.
func (s *Server) RegisterOnShutdown(f func()) {
	s.mu.Lock()
	s.onShutdown = append(s.onShutdown, f)
	s.mu.Unlock()
}

// Shutdown stops accepting, closes idle connections, tells HTTP/2 clients
// to go away, and waits for active requests to finish, or for ctx to be
// done, whose error it then returns. Hijacked connections are not tracked.
func (s *Server) Shutdown(ctx context.Context) error {
	s.inShutdown.Store(true)
	s.mu.Lock()
	err := s.closeListenersLocked()
	for _, f := range s.onShutdown {
		go f()
	}
	for hc := range s.h2conns {
		hc.goAway()
	}
	for _, l := range s.loops {
		l.wake()
	}
	s.mu.Unlock()
	interval := time.Millisecond
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		if s.closeIdle() {
			s.serving.Wait()
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			interval = min(2*interval, 100*time.Millisecond)
			timer.Reset(interval)
		}
	}
}

// Close closes the listeners and every tracked connection at once.
func (s *Server) Close() error {
	s.inShutdown.Store(true)
	s.mu.Lock()
	err := s.closeListenersLocked()
	for c := range s.conns {
		c.forceClose()
	}
	for hc := range s.h2conns {
		hc.nc.Close()
	}
	for _, l := range s.loops {
		l.wake()
	}
	s.mu.Unlock()
	return err
}

func (s *Server) closeListenersLocked() error {
	var err error
	for ln := range s.listeners {
		if cerr := (*ln).Close(); cerr != nil && err == nil {
			err = cerr
		}
	}
	return err
}

// closeIdle closes the idle connections and reports whether none remain.
func (s *Server) closeIdle() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for c := range s.conns {
		if c.state.CompareAndSwap(stateIdle, stateClosed) || c.state.CompareAndSwap(stateNew, stateClosed) {
			c.forceClose()
		}
	}
	return len(s.conns) == 0 && len(s.h2conns) == 0 && s.loopsIdleLocked()
}

// forceClose closes a tracked connection; s.mu is held.
func (c *conn) forceClose() {
	if c.closeNC != nil {
		c.closeNC.Close()
	} else if c.closeLoop != nil {
		c.closeLoop.wake()
	}
}
