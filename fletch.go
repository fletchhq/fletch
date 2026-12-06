// Package fletch composes the standalone Fletch modules into an app: the
// router, Crest elements, Live, assets, images, and the pluggable
// subsystems, each with a default that needs no external service.
package fletch

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cache"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/config"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/slot"
	"github.com/fletchhq/fletch/data"
	alpinert "github.com/fletchhq/fletch/elements/alpine/rt"
	csrfrt "github.com/fletchhq/fletch/elements/csrf/rt"
	imgrt "github.com/fletchhq/fletch/elements/img/rt"
	"github.com/fletchhq/fletch/httpengine"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
	"github.com/fletchhq/fletch/mail"
	"github.com/fletchhq/fletch/nock/migrate"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/storage"
)

// Version is the Fletch version reported by fletch ax inspect.
const Version = "0.3.0"

type (
	// Ctx is the per-request context of a route handler.
	Ctx = router.Ctx
	// Input is the request type of a typed route.
	Input = router.Input
	// Public is embedded in an Input to allow any caller.
	Public = router.Public
)

// App is a configured Fletch application.
type App struct {
	routes   []func(*router.Router)
	ropts    []router.Option
	router   *router.Router
	assets   assets.Resolver
	images   images.Service
	imageOpt []images.Option
	storage  storage.Store
	disks    *storage.Manager
	cache    cache.Cache
	queue    quiver.Queue
	sessions auth.SessionStore
	auth     auth.Authenticator
	pubsub   pubsub.Broker
	mailer   mail.Mailer
	db       *sql.DB
	elements []plugin.ElementPlugin
	alpine   *alpine.Bundle
	static   *staticFrontend
	obs      Observability
	now      func() time.Time
	noWorker bool
	commands []cli.Command
	dash     DevDashboard

	handler      http.Handler
	modules      []string
	startHooks   []func(context.Context) error
	stopHooks    []func(context.Context) error
	pool         any
	replica      *sql.DB
	nock         NockDB
	migrations   fs.FS
	seeders      []migrate.Seeder
	auditRec     audit.Recorder
	adminBundle  *alpine.Bundle
	adminPanels  []AdminPanel
	auditOnce    sync.Once
	audited      map[string]string
	openapi      []byte
	storageSet   bool
	disksOnce    sync.Once
	health       healthConfig
	allowMemQ    bool
	memQueue     bool
	redactPanics bool
	lives        liveSet
	streams      streamSet
	configReport *config.Report
	fastServer   bool
	fastOpts     []httpengine.Option
	fast         *fastScope

	started  atomic.Bool
	working  atomic.Bool
	stopping atomic.Bool
}

// logServerError is the default router.WithErrorReporter. The router reports
// only server-side errors, so a 4xx is never logged here.
func logServerError(ctx context.Context, err error) {
	attrs := []any{"status", router.ReportedStatus(ctx), "request_id", RequestIDFrom(ctx), "error", err}
	if m, p := requestLine(ctx); m != "" {
		attrs = append([]any{"method", m, "path", p}, attrs...)
	}
	slog.ErrorContext(ctx, "fletch: handler error", attrs...)
	recordServerError(ctx, err)
}

type requestLineKey struct{}

func requestLine(ctx context.Context) (method, path string) {
	switch v := ctx.Value(requestLineKey{}).(type) {
	case *http.Request:
		if v != nil {
			return v.Method, v.URL.Path
		}
	case fastLine:
		return v.method, v.path
	}
	return "", ""
}

// devAX mounts the runtime AX tools; it is set only in fletchdev builds.
var devAX func(*App)

// Option configures New.
type Option func(*App)

// WithRoutes registers routes on the app's router. It may be given more than
// once; the functions run in order.
func WithRoutes(fn func(*router.Router)) Option {
	return func(a *App) { a.routes = append(a.routes, fn) }
}

// WithRouterOptions passes options to the app's router: router.MapError,
// router.WithErrorMapper, router.WithErrorPage, router.WithErrorReporter.
// It may be given more than once; the options apply in order, after the
// defaults, so a router.WithErrorReporter here replaces the default one that
// logs 5xx errors.
func WithRouterOptions(opts ...router.Option) Option {
	return func(a *App) { a.ropts = append(a.ropts, opts...) }
}

// WithAssets sets the asset Resolver. Default: an empty manifest.
func WithAssets(r assets.Resolver) Option { return func(a *App) { a.assets = r } }

// WithImages sets the image Service. Default: images.New() reading stored
// images from the app's storage (see WithStorage). A service given here
// replaces that wiring.
func WithImages(s images.Service) Option { return func(a *App) { a.images = s } }

// WithImageOptions configures the default image Service, such as
// images.WithPresets and images.WithAuthorizer, on top of its storage
// wiring. They can override that wiring. It has no effect when WithImages
// is given.
func WithImageOptions(opts ...images.Option) Option {
	return func(a *App) { a.imageOpt = append(a.imageOpt, opts...) }
}

// WithDB sets the application database. Handlers and Live sessions reach it
// with DB(ctx). When no queue or session store is given, a SQLite database
// also backs them: a quiver/sqlite queue and database-backed sessions.
func WithDB(db *sql.DB) Option { return func(a *App) { a.db = db } }

// WithStorage sets the upload store. Default: disk under data/uploads. The
// default image Service reads images.Stored refs from it, and keeps variants
// in memory when the store is in memory. Stored refs still need an
// images.Authorizer, so an app that renders them passes its own WithImages.
func WithStorage(s storage.Store) Option { return func(a *App) { a.storage = s } }

// WithStorageManager sets named storage disks. Without WithStorage, the
// manager's default disk is also the upload store that Storage returns.
func WithStorageManager(m *storage.Manager) Option { return func(a *App) { a.disks = m } }

// WithCache sets the cache. Default: a 64 MiB in-process LRU.
func WithCache(c cache.Cache) Option { return func(a *App) { a.cache = c } }

// WithQuiver sets the job queue. Default: an in-process queue, or quiver/sqlite
// over the WithDB database when it is SQLite.
func WithQuiver(q quiver.Queue) Option { return func(a *App) { a.queue = q } }

// WithSessions sets the session store. Default: in process, or the WithDB
// database.
func WithSessions(s auth.SessionStore) Option { return func(a *App) { a.sessions = s } }

// WithAuth sets the Authenticator. Default: every request is unauthenticated.
func WithAuth(au auth.Authenticator) Option { return func(a *App) { a.auth = au } }

// WithPubSub sets the pub/sub Broker. Default: in process. The App wraps
// it in a pubsub.Bus unless it is one, so pass a Bus to add middleware,
// observers, or an outbox.
func WithPubSub(b pubsub.Broker) Option { return func(a *App) { a.pubsub = b } }

// WithMailer sets the Mailer. Default: an in-process outbox that sends nothing.
func WithMailer(m mail.Mailer) Option { return func(a *App) { a.mailer = m } }

// Observability is a tracing and metrics provider, such as the one in
// github.com/fletchhq/fletch/obs. Its methods use only types of the
// standard library and the leaf modules, so fletch itself does not depend
// on OpenTelemetry or Prometheus.
type Observability interface {
	RouterObserver() router.Observer
	LiveObserver() live.Observer
	QuiverObserver() quiver.Observer
	// MetricsHandler serves the metrics at MetricsPath.
	MetricsHandler() http.Handler
	// MetricsPath is where the app mounts MetricsHandler, or "" for
	// nowhere.
	MetricsPath() string
	// Describe reports the provider for fletch ax inspect, with secrets
	// already redacted.
	Describe() (provider string, settings map[string]string)
}

// WithClock sets the clock of the app. The default session store, the
// default job queue, and App.SessionCookie read it, so a session's expiry in
// the store and in its cookie never disagree and delayed jobs and schedules
// run on the same time as the app. App.Clock hands it to anything else that
// needs the same time (live.WithClock, a queue given to WithQuiver). A store,
// cookie, or queue you build yourself reads its own clock: give it the same
// one (auth.WithClock, auth.WithCookieClock, quiver.WithClock) or sessions
// can look expired right after login.
func WithClock(now func() time.Time) Option {
	return func(a *App) {
		if now != nil {
			a.now = now
		}
	}
}

// WithoutQueueWorker keeps Start and ListenAndServe from running the job
// queue's workers, for a web process whose jobs run elsewhere or a main that
// calls Quiver().Run itself.
func WithoutQueueWorker() Option { return func(a *App) { a.noWorker = true } }

// WithObservability traces and measures the app with o: every request the
// router serves, every Live page made with Live or MountLive, and the
// default queue. A queue given to WithQuiver needs
// quiver.WithObserver(o.QuiverObserver()), and the database given to WithDB
// needs data.OpenObserved or data.ObserveConnector, since both are built
// before the app.
func WithObservability(o Observability) Option { return func(a *App) { a.obs = o } }

// WithElements reports Crest element plugins in fletch ax inspect. The
// compiler itself gets its plugins from fletch.plugins.go.
func WithElements(ps ...plugin.ElementPlugin) Option {
	return func(a *App) { a.elements = append(a.elements, ps...) }
}

// New builds an App. It does no I/O: providers open connections and files
// on first use.
func New(opts ...Option) *App {
	a := &App{}
	for _, o := range opts {
		o(a)
	}
	a.adoptDatabases()
	if a.assets == nil {
		a.assets = assets.NewFSResolver(noAssets{}, assets.Manifest{})
	}
	a.storageSet = a.storage != nil || a.disks != nil
	if a.storage == nil && a.disks != nil {
		if d := a.disks.Default(); d != nil {
			a.storage = d
		} else {
			a.storage = a.disks
		}
	}
	if a.storage == nil {
		a.storage = defaultStorage()
	}
	if a.images == nil {
		a.images = defaultImages(a.storage, a.imageOpt)
	}
	if a.cache == nil {
		a.cache = defaultCache()
	}
	if a.now == nil {
		a.now = time.Now
	}
	if a.queue == nil {
		jobs := devJobObserver{}
		if a.obs != nil {
			jobs.next = a.obs.QuiverObserver()
		}
		qopts := []quiver.Option{quiver.WithClock(a.now), quiver.WithObserver(jobs)}
		a.queue = defaultQueue(a.db, qopts...)
		a.memQueue = a.db != nil && isPostgres(a.db)
	}
	if a.sessions == nil {
		a.sessions = defaultSessions(a.db, a.now)
	}
	if a.auth == nil {
		a.auth = defaultAuth()
	}
	if a.pubsub == nil {
		a.pubsub = defaultBroker()
	}
	if _, ok := a.pubsub.(*pubsub.Bus); !ok {
		a.pubsub = pubsub.NewBus(a.pubsub)
	}
	if a.mailer == nil {
		a.mailer = defaultMailer()
	}
	ropts := []router.Option{router.WithErrorReporter(logServerError), router.WithRenderObserver(renderSpan)}
	if o := a.routerObserver(); o != nil {
		ropts = append(ropts, router.WithObserver(o))
	}
	ropts = append(ropts, a.ropts...)
	a.router = router.New(ropts...)
	static := a.requestEnv(&renderEnv{assets: a.assets, images: a.images, alpine: a.alpine})
	a.router.UseFastBypass(a.defaultMiddleware(static))
	a.fast = newFastScope(static, a)
	if a.obs != nil {
		if path := a.obs.MetricsPath(); path != "" {
			a.router.Handle(http.MethodGet, path, a.obs.MetricsHandler(), router.WithName("fletch.metrics"))
		}
	}
	if a.auditRec != nil {
		a.router.Use(a.auditMiddleware)
	}
	for _, fn := range a.routes {
		fn(a.router)
	}
	a.mountStaticFrontend()
	if a.openapi != nil {
		a.ServeOpenAPI("/openapi.json", a.openapi)
	}
	if devAX != nil {
		devAX(a)
	}
	a.router.Mount("/assets/", a.assets.Handler())
	if h, ok := a.images.(interface{ Handler() http.Handler }); ok {
		if ih := h.Handler(); ih != nil {
			a.router.Mount("/_fletch/img/", ih)
		}
	}
	a.router.Handle(http.MethodGet, client.Path(), client.Handler())
	if a.alpine != nil {
		h := a.alpine.Handler()
		for _, p := range a.alpine.Paths() {
			a.router.Handle(http.MethodGet, p, h)
		}
	}
	a.handler = a.outerHandler()
	return a
}

// Start runs the app's background work until ctx is done: the job queue's
// workers (Quiver().Run), unless WithoutQueueWorker, and the pub/sub
// outbox relay when the Bus has one. It returns at once with
// a channel that is closed once that work has stopped, after in-flight jobs
// finish. An App starts once; a second call is an error.
func (a *App) Start(ctx context.Context) (<-chan struct{}, error) {
	if !a.started.CompareAndSwap(false, true) {
		return nil, errors.New("fletch: App.Start called twice")
	}
	if err := a.checkQueue(); err != nil {
		return nil, err
	}
	if err := a.runStartHooks(ctx); err != nil {
		return nil, err
	}
	if bus := a.PubSubBus(); bus != nil {
		bus.Start()
	}
	done := make(chan struct{})
	if a.noWorker {
		go func() {
			<-ctx.Done()
			close(done)
		}()
		return done, nil
	}
	a.working.Store(true)
	go func() {
		defer close(done)
		defer a.working.Store(false)
		if err := a.queue.Run(ctx); err != nil {
			slog.Error("fletch: job queue stopped", "error", err)
		}
	}()
	return done, nil
}

// shutdownGrace is how long a graceful stop takes at most, by default.
const shutdownGrace = 10 * time.Second

// ListenAndServe serves the app on addr and runs its background work (see
// Start) until ctx is done. It then stops gracefully, as Run does, within
// 10 seconds, without closing the app's providers.
func (a *App) ListenAndServe(ctx context.Context, addr string) error {
	ln, err := a.listen(addr)
	if err != nil {
		return err
	}
	cfg := devServeConfig(os.Getenv)
	if cfg.dev {
		cfg.out = os.Stdout
	}
	return a.serveWith(ctx, ln, cfg)
}

func (a *App) serve(ctx context.Context, ln net.Listener) error {
	return a.serveWith(ctx, ln, serveConfig{})
}

// serveWith serves the app on ln. In dev mode it also logs requests to cfg.out,
// keeps them for the dev dashboard, and serves the dashboard on its own
// port. With cfg.out set it prints the startup banner there.
func (a *App) serveWith(ctx context.Context, ln net.Listener, cfg serveConfig) error {
	handler := a.handler
	appURL, _ := cli.LocalURL(ln.Addr().String())
	httpsURL := ""
	if cfg.https {
		if !cfg.dev {
			ln.Close()
			return errHTTPSNeedsDev
		}
		tlsLn, u, info, err := devHTTPS(ln)
		if err != nil {
			ln.Close()
			return err
		}
		ln, appURL, httpsURL, cfg.tls = tlsLn, u, u, info
	}
	if pub := supervisedURL(); pub != "" {
		appURL = pub
	}
	dashURL := ""
	if cfg.dev {
		ring := &requestRing{}
		handler = devRequestLog(handler, ring, cfg.out)
		if !cfg.noDash && !a.dash.Disabled {
			url, stopDash, err := a.startDashboard(cfg, ln, ring, appURL)
			if err != nil {
				ln.Close()
				return err
			}
			defer stopDash()
			dashURL = url
		}
	}
	workCtx, stopWorkers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopWorkers()
	done, err := a.Start(workCtx)
	if err != nil {
		ln.Close()
		return err
	}
	if cfg.out != nil && supervisedURL() == "" {
		a.writeBanner(cfg.out, banner{dev: cfg.dev, addr: ln.Addr().String(), appURL: httpsURL, dashURL: dashURL, ready: time.Since(processStart)}, net.InterfaceAddrs)
	}
	srv := a.newServer(handler, cfg.dev)
	served := make(chan error, 1)
	go func() { served <- srv.Serve(ln) }()
	select {
	case <-ctx.Done():
		err = a.stop(srv, served, stopWorkers, done, cfg)
	case err = <-served:
		stopWorkers()
		<-done
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Router returns the app's router, with the routes from WithRoutes, the
// asset handler mounted at /assets/, and the Live runtime.
func (a *App) Router() *router.Router { return a.router }

// Handler returns the app's HTTP handler: the router behind the health
// endpoints, trace propagation, and the tracking that lets a graceful stop
// end streaming responses.
func (a *App) Handler() http.Handler { return a.handler }

// Storage returns the upload store.
func (a *App) Storage() storage.Store { return a.storage }

// StorageManager returns the disks given with WithStorageManager. An app
// given only WithStorage gets a one-disk manager named "default" around
// that store; an app given neither gets nil.
func (a *App) StorageManager() *storage.Manager {
	if a.disks != nil || !a.storageSet {
		return a.disks
	}
	a.disksOnce.Do(func() { a.disks = storage.NewManager("default", a.storage) })
	return a.disks
}

// Cache returns the cache.
func (a *App) Cache() cache.Cache { return a.cache }

// Quiver returns the job queue.
func (a *App) Quiver() quiver.Queue { return a.queue }

// Clock returns the app's clock: time.Now, or the one given to WithClock.
func (a *App) Clock() func() time.Time { return a.now }

// SessionCookie returns a SessionCookie over the app's session store that
// shares the app's clock. Options given to it override that default.
//
// Sessions it logs out or revokes are evicted from every Live page of the
// app (see live.Handler.EvictBinding) when those pages bind sessions with
// the cookie's BindingKey.
func (a *App) SessionCookie(secret []byte, opts ...auth.CookieOption) (*auth.SessionCookie, error) {
	opts = append([]auth.CookieOption{auth.WithCookieClock(a.now), auth.WithOnSessionRevoked(func(key string) { a.EvictLiveBinding(key) })}, opts...)
	return auth.NewSessionCookie(a.sessions, secret, opts...)
}

// Sessions returns the session store.
func (a *App) Sessions() auth.SessionStore { return a.sessions }

// Auth returns the Authenticator.
func (a *App) Auth() auth.Authenticator { return a.auth }

// PubSub returns the pub/sub Broker, a *pubsub.Bus.
func (a *App) PubSub() pubsub.Broker { return a.pubsub }

// PubSubBus returns the Bus around the pub/sub Broker, for observers such
// as the dev dashboard.
func (a *App) PubSubBus() *pubsub.Bus {
	bus, _ := a.pubsub.(*pubsub.Bus)
	return bus
}

// Mailer returns the Mailer.
func (a *App) Mailer() mail.Mailer { return a.mailer }

// Assets returns the asset Resolver.
func (a *App) Assets() assets.Resolver { return a.assets }

// Images returns the image Service.
func (a *App) Images() images.Service { return a.images }

// DB returns the database given to WithDB, or nil.
func (a *App) DB() *sql.DB { return a.db }

// Live returns the handler of one Live page.
//
// The view renders with the app's asset resolver and image service, so
// crest.AssetURL and <f:img> work in Mount, actions, and re-renders.
//
// The page reports to the WithObservability provider of the app whose
// router serves it. A live.WithObserver in opts replaces that.
func Live(fn func() live.Component, opts ...live.Option) http.Handler {
	fwd := &liveForward{}
	opts = append([]live.Option{
		live.WithObserver(fwd),
		live.WithRequestID(func(r *http.Request) string { return RequestIDFrom(r.Context()) }),
		live.WithDevErrors(os.Getenv("FLETCH_DEV") == "1"),
		live.WithCSRFToken(func(r *http.Request) string { return csrfrt.Token(r.Context()) }),
		live.WithSignalNames(alpineEnabled),
		live.WithBuildID(BuildID()),
	}, opts...)
	return &liveEntry{Handler: live.New(func() live.Component {
		c := fn()
		fwd.setView(c)
		return &envView{Component: c}
	}, opts...)}
}

type liveObserverKey struct{}

type liveTarget struct{ live.Observer }

// liveForward is the live.Observer of every Live page. A page is built
// before any app serves it, so it binds to the app's observer on its first
// mount, which always comes before the session's other callbacks and runs
// with the request's context. Until then it does nothing. Live sees every
// view as an envView, so it reports the type of the view inside instead.
type liveForward struct {
	to   atomic.Pointer[liveTarget]
	view atomic.Pointer[string]
}

func (f *liveForward) setView(c live.Component) {
	if f.view.Load() != nil {
		return
	}
	t := reflect.TypeOf(c)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t != nil {
		name := t.String()
		f.view.Store(&name)
	}
}

func (f *liveForward) name(view string) string {
	if v := f.view.Load(); v != nil {
		return *v
	}
	return view
}

func noEnd(error) {}

func (f *liveForward) StartMount(ctx context.Context, view string) (context.Context, func(error)) {
	if t, _ := ctx.Value(liveObserverKey{}).(*liveTarget); t != nil && f.to.Load() != t {
		f.to.Store(t)
	}
	if t := f.to.Load(); t != nil {
		return t.StartMount(ctx, f.name(view))
	}
	return ctx, noEnd
}

func (f *liveForward) StartEvent(ctx context.Context, view, event string) (context.Context, func(error)) {
	if t := f.to.Load(); t != nil {
		return t.StartEvent(ctx, f.name(view), event)
	}
	return ctx, noEnd
}

func (f *liveForward) SessionChanged(view, change string, dActive, dDetached int) {
	if t := f.to.Load(); t != nil {
		t.SessionChanged(f.name(view), change, dActive, dDetached)
	}
}

func (f *liveForward) SessionMemory(view string, sessionBytes, dBytes int64) {
	if t := f.to.Load(); t != nil {
		t.SessionMemory(f.name(view), sessionBytes, dBytes)
	}
}

type renderEnv struct {
	assets assets.Resolver
	images images.Service
	alpine *alpine.Bundle
}

type renderEnvKey struct{}

func withRenderEnv(ctx context.Context, env *renderEnv) context.Context {
	ctx = context.WithValue(ctx, renderEnvKey{}, env)
	ctx = imgrt.WithService(ctx, env.images)
	ctx = assets.NewContext(ctx, env.assets)
	if env.alpine != nil {
		ctx = alpinert.WithTags(ctx, alpineTags(env.alpine))
	}
	return crest.WithAssetResolver(ctx, crest.AssetResolverFunc(func(logical string) string {
		if asset, err := env.assets.Resolve(ctx, logical); err == nil && asset.URL != "" {
			return asset.URL
		}
		return logical
	}))
}

// envView installs the app's render context into the Live session's
// context when the view mounts, since a session outlives its request.
type envView struct {
	live.Component
}

func (v *envView) Mount(c *live.Ctx) error {
	if r := c.Request(); r != nil {
		if env, _ := r.Context().Value(renderEnvKey{}).(*renderEnv); env != nil {
			c.Context = withRenderEnv(c.Context, env)
		}
		if tok := csrfrt.Token(r.Context()); tok != "" && !live.IsShell(c) {
			c.Context = csrfrt.WithToken(c.Context, tok)
		}
	}
	if err := v.Component.Mount(c); err != nil {
		return err
	}
	devLive.add(c, v.Component)
	return nil
}

// RenderSlots renders the view and, in fletchdev builds, records its state
// for the live_state tool.
func (v *envView) RenderSlots(t *slot.Track) slot.Rendered {
	r := v.Component.RenderSlots(t)
	devLive.snapshot(v.Component)
	return r
}

func (v *envView) Recover(c *live.Ctx, rec live.Recovery) error {
	if rv, ok := v.Component.(live.Recoverer); ok {
		return rv.Recover(c, rec)
	}
	return nil
}

func (v *envView) Head() template.HTML {
	if hp, ok := v.Component.(live.HeadProvider); ok {
		return hp.Head()
	}
	return ""
}

func (v *envView) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	if eh, ok := v.Component.(live.EventHandler); ok {
		return eh.HandleEvent(c, name, payload)
	}
	return fmt.Errorf("fletch: %T has no HandleEvent for pushed event %q", v.Component, name)
}

func (v *envView) CrestSignals() []any {
	if src, ok := v.Component.(slot.SignalSource); ok {
		return src.CrestSignals()
	}
	return nil
}

func (v *envView) CrestSignalNames() []string {
	if n, ok := v.Component.(slot.SignalNamer); ok {
		return n.CrestSignalNames()
	}
	return nil
}

// MountLive registers a Live page on r as a named GET route of kind "live",
// plus an unnamed POST on the same path for the SSE+POST transport's join
// and events. The page's WebSocket attaches to the GET. With
// WithStaticFrontend the page also answers at LivePrefix+path.
func MountLive(r *router.Router, name, path string, fn func() live.Component, opts ...live.Option) {
	h := Live(fn, opts...)
	r.Handle(http.MethodGet, path, h, router.WithName(name), router.WithKind("live"))
	r.Handle(http.MethodPost, path, h, router.WithKind("live"))
}

// CSRF returns the auth.CSRF middleware with the token also installed where
// <f:csrf /> reads it, in the request context and in the context of a Live
// view mounted by that request. Install it with Router.Use after
// auth.OriginProtection; opts are those of auth.CSRF. Live pages served by
// Live or MountLive carry the token on their root, and the Live runtime
// sends it in the X-CSRF-Token header, so keep the default header name when
// the app has Live pages.
//
// With WithStaticFrontend, Live endpoints and StaticFrontend.Forms paths
// check the Origin instead of the token: a request from an allowed origin
// passes, and a POST with neither an Origin nor Sec-Fetch-Site:
// same-origin is refused.
func CSRF(secret []byte, opts ...auth.CSRFOption) (func(http.Handler) http.Handler, error) {
	opts = append(opts, auth.WithCSRFContext(csrfrt.WithToken))
	mw, err := auth.CSRF(secret, opts...)
	if err != nil {
		return nil, err
	}
	return func(next http.Handler) http.Handler { return staticCSRF(mw(next), next) }, nil
}

// DB returns the database of the request that reached ctx: the one given to
// WithDB, or nil. In a Live view it works with the *live.Ctx of Mount and
// of actions.
func DB(ctx context.Context) *sql.DB {
	if db := data.DB(ctx); db != nil {
		return db
	}
	if lc, ok := ctx.(*live.Ctx); ok {
		if r := lc.Request(); r != nil {
			return data.DB(r.Context())
		}
	}
	return nil
}

// inspectSections are the sections --fletch-inspect can print.
var inspectSections = []string{"admin", "assets", "commands", "components", "config", "elements", "images", "jobs", "live", "pubsub", "routes", "storage", "subsystems"}

// HandleInspectFlag answers --fletch-inspect [section] (or
// --fletch-inspect=section) in args by writing the inspect document as JSON
// to w, and reports whether it did. A main function calls it before starting
// the server, so an agent can read the app's configuration without running
// it. Without a section it prints the whole report.
func (a *App) HandleInspectFlag(args []string, w io.Writer) bool {
	for i, arg := range args {
		section, found := "", false
		switch {
		case arg == "--fletch-inspect":
			found = true
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				section = args[i+1]
			}
		case strings.HasPrefix(arg, "--fletch-inspect="):
			found, section = true, strings.TrimPrefix(arg, "--fletch-inspect=")
		}
		if !found {
			continue
		}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		if v, ok := a.inspectSection(section); ok {
			_ = enc.Encode(v)
		} else {
			_ = enc.Encode(map[string]any{"error": "unknown section " + section, "sections": inspectSections})
		}
		return true
	}
	return false
}

// inspectSection returns one section of Inspect, or all of it for "".
func (a *App) inspectSection(section string) (any, bool) {
	reg := a.Registry()
	rep := a.inspect(reg)
	switch section {
	case "":
		return rep, true
	case "subsystems":
		return rep.Subsystems, true
	case "assets":
		return rep.Assets, true
	case "images":
		return rep.Images, true
	case "elements":
		return rep.Elements, true
	case "routes":
		return rep.Routes, true
	case "components", "live":
		return rep.Live, true
	case "commands":
		return reg.Commands(), true
	case "config":
		if rep.Config == nil {
			return &ax.ConfigInspect{LoadedFiles: []string{}, Entries: []ax.ConfigEntry{}}, true
		}
		return rep.Config, true
	case "storage":
		return rep.Storage, true
	case "jobs":
		return rep.Jobs, true
	case "pubsub":
		return rep.PubSub, true
	case "admin":
		return orEmpty(rep.Admin), true
	case "hosts":
		if rep.Hosts == nil {
			return a.buildHostsInspect(), true
		}
		return rep.Hosts, true
	}
	return nil, false
}

// Registry collects the app's routes, subsystems, assets, images, and
// elements for AX.
func (a *App) Registry() *ax.Registry {
	reg := ax.NewRegistry(Version)
	for _, r := range a.router.RouteTable() {
		reg.AddRoute(ax.RouteInfo{Method: r.Method, Host: r.Host, Pattern: r.Path, Name: r.Name, InputType: r.Input, OutputType: r.Output})
	}

	ad := a.assets.Describe()
	reg.SetSubsystem("assets", info(ad.Provider, ad.Settings))
	reg.SetAssets(ax.AssetsInspect{
		Transformers: ad.Transformers,
		CDN:          sanitizeURL(ad.CDN),
		Precompress:  ad.Precompress,
		SRI:          ad.SRI,
		Manifest:     ax.ManifestInspect{Entries: ad.ManifestEntries},
	})

	id := a.images.Describe()
	reg.SetSubsystem("images", ax.SubsystemInfo{Provider: id.Provider, Processor: id.Processor, Store: id.Store})
	reg.SetImages(imagesInspect(id))

	for name, s := range map[string]ax.SubsystemInfo{
		"storage":  describeStorageDisks(a.storage, a.StorageManager()),
		"cache":    describeCache(a.cache),
		"quiver":   a.describeQueue(),
		"sessions": describeSessions(a.sessions),
		"auth":     describeAuth(a.auth),
		"pubsub":   describeBroker(a.pubsub),
		"mailer":   describeMailer(a.mailer),
	} {
		reg.SetSubsystem(name, s)
	}

	if a.configReport != nil {
		reg.SetConfig(configInspect(a.configReport))
	}
	if len(a.adminPanels) > 0 {
		reg.SetAdmin(adminInspect(a.adminPanels))
	}

	if a.obs != nil {
		reg.SetSubsystem("observability", info(a.obs.Describe()))
	}
	if a.alpine != nil {
		reg.SetSubsystem("alpine", describeAlpine(a.alpine))
	}

	for _, p := range a.elements {
		reg.AddElement(elementInspect(p))
	}
	for _, c := range a.Commands() {
		reg.AddCommand(commandInspect(c))
	}
	for _, r := range a.router.RouteTable() {
		if r.Kind == "live" && r.Method == http.MethodGet {
			name := r.Name
			if name == "" {
				name = r.Path
			}
			ci := ax.ComponentInfo{Name: name, Kind: "live", Path: r.Path}
			if a.static != nil && r.Host == "" {
				ci.Endpoint = LivePrefix + r.Path
			}
			reg.AddComponent(ci)
		}
	}
	if a.static != nil {
		sf := a.static.cfg
		reg.SetSubsystem("static_frontend", info("cors", map[string]string{
			"origins":  strings.Join(sf.Origins, ","),
			"cookies":  strconv.FormatBool(sf.Credentials),
			"forms":    strings.Join(sf.Forms, ","),
			"contract": ContractPath,
		}))
	}
	return reg
}

// describeQueue adds whether Start runs the queue's workers
// (workers_enabled). workers_running appears only while this process runs
// them: fletch ax inspect reads a cold --fletch-inspect process, where
// "false" would wrongly describe a deployed app whose workers are running.
func (a *App) describeQueue() ax.SubsystemInfo {
	qi := describeQueue(a.queue)
	settings := make(map[string]string, len(qi.Settings)+2)
	for k, v := range qi.Settings {
		settings[k] = v
	}
	settings["workers_enabled"] = strconv.FormatBool(!a.noWorker)
	if a.working.Load() {
		settings["workers_running"] = "true"
	} else {
		delete(settings, "workers_running")
	}
	qi.Settings = settings
	return qi
}

// Inspect returns the fletch ax inspect document.
func (a *App) Inspect() ax.InspectReport { return a.inspect(a.Registry()) }

// inspect is reg's report with the routes, Live pages, jobs, pub/sub, and
// storage sections, every list non-nil and sorted.
func (a *App) inspect(reg *ax.Registry) ax.InspectReport {
	rep := reg.Report()
	rep.Routes = orEmpty(reg.Routes())
	rep.Live = orEmpty(reg.Components())
	rep.Hosts = a.hostsInspect()

	si := rep.Subsystems["storage"]
	rep.Storage = &ax.StorageInspect{Source: "app", Default: si.Default, Disks: orEmpty(si.Disks)}

	qi := rep.Subsystems["quiver"]
	jobs := &ax.JobsInspect{
		Provider: qi.Provider, Settings: qi.Settings,
		Capabilities: sortedCopy(a.queue.Describe().Capabilities),
		Kinds:        []string{}, Schedules: []ax.ScheduleInspect{},
	}
	if in, ok := a.queue.(quiver.Inspector); ok {
		jobs.Kinds = sortedCopy(in.Kinds())
		for _, s := range in.Schedules() {
			jobs.Schedules = append(jobs.Schedules, ax.ScheduleInspect{Name: s.Name, Spec: s.Spec, Kind: s.Kind})
		}
		slices.SortFunc(jobs.Schedules, func(x, y ax.ScheduleInspect) int { return strings.Compare(x.Name, y.Name) })
	}
	rep.Jobs = jobs

	pi := rep.Subsystems["pubsub"]
	rep.PubSub = &ax.PubSubInspect{
		Provider: pi.Provider, Settings: pi.Settings,
		Capabilities: sortedCopy(pi.Capabilities), Topics: sortedCopy(pi.Topics), Groups: sortedCopy(pi.Groups),
	}
	rep.DBConnections = a.dbConnections(context.Background())
	return rep
}

// askPath is where Caddy's on-demand TLS ask request lands.
const askPath = "/_fletch/tls/ask"

// hostsInspect returns the hosts section, or nil for an app that does not
// use Host groups, forwarded headers, or the ask endpoint.
func (a *App) hostsInspect() *ax.HostsInspect {
	h := a.buildHostsInspect()
	if !h.Enabled && !h.Forwarded.Enabled && !h.Ask.Registered {
		return nil
	}
	return h
}

func (a *App) buildHostsInspect() *ax.HostsInspect {
	h := &ax.HostsInspect{Fallthrough: a.router.HostFallthrough(), Groups: []ax.HostGroupInspect{}, Ask: ax.AskInspect{Path: askPath, HostAgnostic: true}}
	for _, g := range a.router.HostGroups() {
		h.Groups = append(h.Groups, ax.HostGroupInspect(g))
	}
	h.Enabled = len(h.Groups) > 0
	f := a.router.Forwarded()
	h.Forwarded = ax.ForwardedInspect(f)
	for _, r := range a.router.RouteTable() {
		if r.Path == askPath || r.Kind == "mount" && strings.HasPrefix(askPath, r.Path) && r.Path != "/" {
			h.Ask.Registered = true
			h.Ask.Host = r.Host
			h.Ask.HostAgnostic = r.Host == ""
			if r.Host == "" {
				break
			}
		}
	}
	return h
}

func sortedCopy(s []string) []string {
	out := slices.Clone(orEmpty(s))
	slices.Sort(out)
	return out
}

// sanitizeURL keeps only the scheme, host, and path of an http(s) CDN
// prefix. Anything else, such as an opaque "https:token" URL, is redacted
// whole, so no part of it reaches AX output.
func sanitizeURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "[redacted]"
	}
	clean := url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path, RawPath: u.RawPath}
	return clean.String()
}

func imagesInspect(d images.Description) ax.ImagesInspect {
	out := ax.ImagesInspect{Sources: d.Sources, SignedTransforms: d.SignedTransforms, MaxPixels: d.MaxPixels}
	for _, f := range d.Formats {
		out.Formats = append(out.Formats, string(f))
	}
	for _, p := range d.Presets {
		pi := ax.PresetInspect{Name: p.Name, Widths: p.Widths, Fit: string(p.Fit), Placeholder: string(p.Placeholder)}
		if aspect, err := p.Aspect.MarshalText(); err == nil {
			pi.Aspect = string(aspect)
		}
		for _, f := range p.Formats {
			pi.Formats = append(pi.Formats, string(f))
		}
		out.Presets = append(out.Presets, pi)
	}
	return out
}

func elementInspect(p plugin.ElementPlugin) ax.ElementInspect {
	spec := p.Spec()
	mode, _ := spec.Mode.MarshalText()
	e := ax.ElementInspect{
		Tag:         spec.Tag,
		Prefix:      spec.Prefix,
		Version:     spec.Version,
		Source:      pluginSource(p),
		Mode:        string(mode),
		RawBody:     spec.RawBody,
		Description: spec.Description,
		Attrs:       make([]ax.AttrInspect, 0, len(spec.Attrs)),
	}
	for _, at := range spec.Attrs {
		e.Attrs = append(e.Attrs, ax.AttrInspect{
			Name: at.Name, Type: string(at.Type), Required: at.Required,
			Enum: at.Enum, Default: at.Default, Doc: at.Doc,
		})
	}
	return e
}

func pluginSource(p plugin.ElementPlugin) string {
	t := reflect.TypeOf(p)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.PkgPath()
}

type requestIDKey struct{}

// RequestIDHeader carries the request ID on requests and responses.
const RequestIDHeader = "X-Request-ID"

// RequestIDFrom returns the request ID that RequestID stored in ctx.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

// RequestID keeps the X-Request-ID of the request, or makes one when it is
// missing or not a short token, sets it on the response, and stores it in
// the request context for RequestIDFrom.
func RequestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(RequestIDHeader)
		if !validRequestID(id) {
			id = newRequestID()
		}
		w.Header().Set(RequestIDHeader, id)
		ctx := context.WithValue(r.Context(), requestIDKey{}, id)
		ctx = context.WithValue(ctx, requestLineKey{}, r)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func validRequestID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
		default:
			return false
		}
	}
	return true
}

// WithRedactedPanics makes the app's panic recovery log "[redacted]" in
// place of the panic value, which can carry request data such as PHI. The
// stack, route, and request ID are still logged.
func WithRedactedPanics() Option { return func(a *App) { a.redactPanics = true } }

// Recover turns a panic in a handler into a 500 with a fixed body. The panic
// and its stack go to the log with the request ID, never to the client.
// http.ErrAbortHandler passes through, as net/http expects. An App built
// with WithRedactedPanics logs "[redacted]" in place of the panic value.
func Recover(next http.Handler) http.Handler { return recoverMiddleware(false)(next) }

func recoverMiddleware(redact bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return recoverHandler(next, redact)
	}
}

func recoverHandler(next http.Handler, redact bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if v == http.ErrAbortHandler {
				panic(v)
			}
			stack := string(debug.Stack())
			if pt, ok := r.Context().Value(panicTraceKey{}).(*panicTrace); ok {
				pt.value, pt.typ, pt.stack = fmt.Sprint(v), fmt.Sprintf("%T", v), stack
			}
			if redact {
				v = redacted
			}
			slog.Error("fletch: handler panicked", "panic", v, "request_id", RequestIDFrom(r.Context()),
				"method", r.Method, "path", r.URL.Path, "stack", stack)
			if !sw.wrote {
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(sw, r)
	})
}

// statusWriter records that a response started, and keeps the optional
// interfaces a WebSocket upgrade and streaming need.
type statusWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *statusWriter) WriteHeader(code int) {
	if code >= 200 || code == http.StatusSwitchingProtocols {
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	w.wrote = true
	http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	w.wrote = true
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
