package fletch

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"reflect"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Module is a self-contained slice of an app, such as modules/billing: it
// registers its routes, jobs, and subscriptions on the app in Register.
type Module interface {
	Name() string
	Register(a *App) error
}

// Mount registers modules in order. A module whose name is empty or already
// mounted is an error, and so is any error from its Register; Mount stops
// at the first one.
func (a *App) Mount(mods ...Module) error {
	for _, m := range mods {
		name := m.Name()
		if name == "" {
			return fmt.Errorf("fletch: module %T has an empty name", m)
		}
		for _, have := range a.modules {
			if have == name {
				return fmt.Errorf("fletch: module %q is already mounted", name)
			}
		}
		if err := m.Register(a); err != nil {
			return fmt.Errorf("fletch: module %s: %w", name, err)
		}
		a.modules = append(a.modules, name)
	}
	return nil
}

// Modules returns the names of the mounted modules, in mount order.
func (a *App) Modules() []string { return append([]string(nil), a.modules...) }

// Use adds middleware around every route and mount of the app, inside the
// built-in request ID, panic recovery, and render context. The first is
// the outermost. Call it before the app serves its first request.
func (a *App) Use(mw ...func(http.Handler) http.Handler) { a.router.Use(mw...) }

// OnStart adds a function that Start runs, in order, before the job
// workers start and the server accepts requests. An error stops the start.
func (a *App) OnStart(fn func(context.Context) error) { a.startHooks = append(a.startHooks, fn) }

// OnShutdown adds a function that a graceful stop runs, in order, after
// requests and jobs have drained and before providers are closed. Its
// context ends with the shutdown grace period.
func (a *App) OnShutdown(fn func(context.Context) error) { a.stopHooks = append(a.stopHooks, fn) }

func (a *App) runStartHooks(ctx context.Context) error {
	for _, fn := range a.startHooks {
		if err := fn(ctx); err != nil {
			return fmt.Errorf("fletch: start hook: %w", err)
		}
	}
	return nil
}

// WithAllowMemoryQueue lets an app on Postgres run without WithQuiver, its
// jobs in process memory, outside dev mode. Without it Start refuses,
// since a restart or a second replica would lose or never see the jobs.
func WithAllowMemoryQueue() Option { return func(a *App) { a.allowMemQ = true } }

var errMemoryQueue = errors.New("fletch: the database is Postgres but no job queue was given, so jobs would live in this process's memory and be lost on restart; pass fletch.WithQuiver (such as quiver/postgres) or opt in with fletch.WithAllowMemoryQueue")

// checkQueue refuses the in-memory fallback queue of a Postgres app outside
// dev mode.
func (a *App) checkQueue() error {
	if !a.memQueue || a.allowMemQ {
		return nil
	}
	if os.Getenv("FLETCH_DEV") == "1" {
		slog.Warn("fletch: jobs run in memory: the database is Postgres but no job queue was given (fletch.WithQuiver)")
		return nil
	}
	return errMemoryQueue
}

// RunOption configures Run.
type RunOption func(*runConfig)

type runConfig struct {
	addr       string
	grace      time.Duration
	deregister time.Duration
}

// WithAddr sets the listen address of Run. Default: $FLETCH_ADDR, then
// :$PORT, then :8080.
func WithAddr(addr string) RunOption { return func(c *runConfig) { c.addr = addr } }

// WithShutdownGrace sets how long a stop may take, from SIGTERM to exit,
// after the deregister delay. Keep it under the orchestrator's kill timeout
// (ECS stopTimeout, up to 120s). Default 10s, or $FLETCH_SHUTDOWN_GRACE.
func WithShutdownGrace(d time.Duration) RunOption { return func(c *runConfig) { c.grace = d } }

// WithDeregisterDelay keeps serving for d after SIGTERM with /readyz already
// failing, so a load balancer stops routing to the replica before it stops
// accepting. Match it to the target group's health check. Default 0, or
// $FLETCH_DEREGISTER_DELAY.
func WithDeregisterDelay(d time.Duration) RunOption { return func(c *runConfig) { c.deregister = d } }

// Run serves app until SIGTERM or SIGINT and then stops it gracefully:
// /readyz fails at once, the deregister delay passes, the listener closes
// and open requests finish, Live sockets close with 1001 so clients move to
// another replica, streaming responses end, job workers stop claiming and
// drain, OnShutdown hooks run, and providers that are io.Closers close.
func Run(a *App, opts ...RunOption) error {
	cfg := runConfig{grace: envDuration("FLETCH_SHUTDOWN_GRACE"), deregister: envDuration("FLETCH_DEREGISTER_DELAY")}
	for _, o := range opts {
		o(&cfg)
	}
	if cfg.addr == "" {
		cfg.addr = listenAddr(os.Getenv)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return err
	}
	sc := devServeConfig(os.Getenv)
	if sc.dev {
		sc.out = os.Stdout
	}
	sc.grace, sc.deregister, sc.closeProviders = cfg.grace, cfg.deregister, true
	return a.serveWith(ctx, ln, sc)
}

func envDuration(name string) time.Duration {
	d, err := time.ParseDuration(os.Getenv(name))
	if err != nil {
		return 0
	}
	return d
}

// stop is the graceful stop of serveWith, once its context is done.
func (a *App) stop(srv *http.Server, served <-chan error, stopWorkers func(), workersDone <-chan struct{}, cfg serveConfig) error {
	a.stopping.Store(true)
	if cfg.deregister > 0 {
		time.Sleep(cfg.deregister)
	}
	grace := cfg.grace
	if grace <= 0 {
		grace = shutdownGrace
	}
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	srv.RegisterOnShutdown(func() {
		if err := a.lives.shutdown(ctx); err != nil {
			slog.Warn("fletch: Live sessions did not all close", "error", err)
		}
		a.streams.cancelAll()
	})
	err := srv.Shutdown(ctx)
	<-served
	stopWorkers()
	select {
	case <-workersDone:
	case <-ctx.Done():
		slog.Warn("fletch: job workers did not drain within the shutdown grace")
	}
	for _, fn := range a.stopHooks {
		if herr := fn(ctx); herr != nil {
			slog.Error("fletch: shutdown hook failed", "error", herr)
		}
	}
	if cfg.closeProviders {
		a.closeProviders()
	}
	return err
}

// closeProviders closes every provider that has a Close method, once each.
func (a *App) closeProviders() {
	var seen []any
	for _, p := range []any{a.queue, a.pubsub, a.cache, a.sessions, a.mailer, a.storage, a.images, a.auditRec, a.nock, a.pool, a.replica, a.db} {
		if p == nil || reflect.ValueOf(p).Kind() == reflect.Pointer && reflect.ValueOf(p).IsNil() {
			continue
		}
		if reflect.TypeOf(p).Comparable() {
			dup := false
			for _, s := range seen {
				dup = dup || s == p
			}
			if dup {
				continue
			}
			seen = append(seen, p)
		}
		if p == any(a.db) && a.nock != nil && a.nock.StdDB() == a.db {
			continue
		}
		switch c := p.(type) {
		case io.Closer:
			if err := c.Close(); err != nil {
				slog.Warn("fletch: closing a provider failed", "provider", fmt.Sprintf("%T", p), "error", err)
			}
		case interface{ Close() }:
			c.Close()
		}
	}
}

// Pinger is implemented by providers that can check their backend: a
// database, a pool, a queue, a broker, a cache, a session store. /readyz
// pings every provider that implements it, or PingContext as *sql.DB does.
type Pinger interface {
	Ping(ctx context.Context) error
}

type healthConfig struct {
	off         bool
	live, ready string
	extra       []namedPinger
	// livePath and readyPath are the paths served, once resolved.
	livePath, readyPath string
	resolvedOnce        sync.Once
}

// readyTimeout bounds the pings of one /readyz request.
const readyTimeout = 2 * time.Second

type namedPinger struct {
	name string
	p    Pinger
}

// WithoutHealthChecks turns off the built-in /healthz and /readyz.
func WithoutHealthChecks() Option { return func(a *App) { a.health.off = true } }

// WithHealthPaths moves the built-in liveness and readiness endpoints. An
// empty path turns that one off. Default /healthz and /readyz.
func WithHealthPaths(live, ready string) Option {
	return func(a *App) { a.health.live, a.health.ready = live, ready }
}

// WithPinger adds a named check to /readyz.
func WithPinger(name string, p Pinger) Option {
	return func(a *App) { a.health.extra = append(a.health.extra, namedPinger{name, p}) }
}

// healthPaths resolves the health endpoints once the routes exist: a path
// the app routes itself stays the app's.
func (a *App) healthPaths() (live, ready string) {
	h := &a.health
	h.resolvedOnce.Do(func() {
		if h.off {
			return
		}
		if h.live == "" && h.ready == "" {
			h.live, h.ready = "/healthz", "/readyz"
		}
		taken := map[string]bool{}
		for _, r := range a.router.Routes() {
			if r.Method == http.MethodGet {
				taken[r.Pattern] = true
			}
		}
		if !taken[h.live] {
			h.livePath = h.live
		}
		if !taken[h.ready] {
			h.readyPath = h.ready
		}
	})
	return h.livePath, h.readyPath
}

func (a *App) pingers() []namedPinger {
	out := []namedPinger{}
	add := func(name string, v any) {
		switch p := v.(type) {
		case Pinger:
			out = append(out, namedPinger{name, p})
		case interface{ PingContext(context.Context) error }:
			out = append(out, namedPinger{name, pingFunc(p.PingContext)})
		}
	}
	switch {
	case a.nock != nil:
		add("database", a.nock.StdDB())
	case a.db != nil:
		add("database", a.db)
	}
	if a.pool != nil {
		add("pool", nativePool(a.pool))
	}
	if a.replica != nil && a.replica != a.db {
		add("replica", a.replica)
	}
	add("queue", a.queue)
	add("pubsub", a.PubSubBus().Unwrap())
	add("cache", a.cache)
	add("sessions", a.sessions)
	return append(out, a.health.extra...)
}

// nativePool is v.Pool() when v wraps a pool that way (data/postgres.Pool,
// nock/postgres.DB), else v.
func nativePool(v any) any {
	m := reflect.ValueOf(v).MethodByName("Pool")
	if m.IsValid() && m.Type().NumIn() == 0 && m.Type().NumOut() == 1 {
		return m.Call(nil)[0].Interface()
	}
	return v
}

type pingFunc func(context.Context) error

func (f pingFunc) Ping(ctx context.Context) error { return f(ctx) }

func (a *App) serveLiveness(w http.ResponseWriter, _ *http.Request) {
	writeHealth(w, http.StatusOK, map[string]any{"status": "ok"})
}

// serveReadiness answers 503 from the start of a graceful stop, and while
// any provider's ping fails. Failures are named, not described, so backend
// errors stay out of the response.
func (a *App) serveReadiness(w http.ResponseWriter, r *http.Request) {
	if a.stopping.Load() {
		writeHealth(w, http.StatusServiceUnavailable, map[string]any{"status": "stopping"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), readyTimeout)
	defer cancel()
	ps := a.pingers()
	results := make([]error, len(ps))
	var wg sync.WaitGroup
	for i, p := range ps {
		wg.Go(func() { results[i] = p.p.Ping(ctx) })
	}
	wg.Wait()
	checks := map[string]string{}
	status := http.StatusOK
	for i, p := range ps {
		checks[p.name] = "ok"
		if results[i] != nil {
			checks[p.name] = "down"
			status = http.StatusServiceUnavailable
			slog.Warn("fletch: readiness check failed", "check", p.name, "error", results[i])
		}
	}
	body := map[string]any{"status": "ok", "checks": checks}
	if status != http.StatusOK {
		body["status"] = "down"
	}
	writeHealth(w, status, body)
}

func writeHealth(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// outerHandler is what the server serves: the health endpoints, incoming
// trace propagation, and streaming-response tracking in front of the
// router.
func (a *App) outerHandler() http.Handler {
	var h http.Handler = a.router
	if a.obs != nil {
		if mw, ok := a.obs.(interface {
			Middleware() func(http.Handler) http.Handler
		}); ok {
			h = mw.Middleware()(h)
		}
	}
	h = a.streams.track(h)
	inner := h
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			live, ready := a.healthPaths()
			switch {
			case live != "" && r.URL.Path == live:
				a.serveLiveness(w, r)
				return
			case ready != "" && r.URL.Path == ready:
				a.serveReadiness(w, r)
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}

// streamSet tracks responses that stream (text/event-stream), so a graceful
// stop can end them instead of waiting out the grace period.
type streamSet struct {
	mu   sync.Mutex
	next int
	m    map[int]context.CancelFunc
}

func (s *streamSet) track(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		sw := &streamWriter{ResponseWriter: w, set: s, cancel: cancel, id: -1}
		defer sw.untrack()
		next.ServeHTTP(sw, r.WithContext(ctx))
	})
}

func (s *streamSet) add(cancel context.CancelFunc) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[int]context.CancelFunc{}
	}
	s.next++
	s.m[s.next] = cancel
	return s.next
}

func (s *streamSet) remove(id int) {
	s.mu.Lock()
	delete(s.m, id)
	s.mu.Unlock()
}

func (s *streamSet) cancelAll() {
	s.mu.Lock()
	fns := make([]context.CancelFunc, 0, len(s.m))
	for _, fn := range s.m {
		fns = append(fns, fn)
	}
	s.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// streamWriter registers its request's cancel func once the response turns
// out to be an event stream.
type streamWriter struct {
	http.ResponseWriter
	set     *streamSet
	cancel  context.CancelFunc
	id      int
	checked bool
}

func (w *streamWriter) check() {
	if w.checked {
		return
	}
	w.checked = true
	if strings.HasPrefix(w.Header().Get("Content-Type"), "text/event-stream") {
		w.id = w.set.add(w.cancel)
	}
}

func (w *streamWriter) untrack() {
	if w.id >= 0 {
		w.set.remove(w.id)
	}
}

func (w *streamWriter) WriteHeader(code int) {
	w.check()
	w.ResponseWriter.WriteHeader(code)
}

func (w *streamWriter) Write(b []byte) (int, error) {
	w.check()
	return w.ResponseWriter.Write(b)
}

func (w *streamWriter) Flush() {
	w.check()
	http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *streamWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *streamWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
