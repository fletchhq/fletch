// Package fletch composes the standalone Fletch modules into an app: the
// router, Crest elements, Live, assets, images, and the pluggable
// subsystems, each with a default that needs no external service.
package fletch

import (
	"net/http"
	"path/filepath"
	"reflect"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
	"github.com/fletchhq/fletch/router"
)

// Version is the Fletch version reported by fletch ax inspect.
const Version = "0.1.0-dev"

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
	router   *router.Router
	assets   assets.Resolver
	images   images.Service
	storage  StorageStore
	cache    Cache
	queue    Queue
	sessions SessionStore
	auth     Authenticator
	pubsub   Broker
	mailer   Mailer
	elements []plugin.ElementPlugin
}

// Option configures New.
type Option func(*App)

// WithRoutes registers routes on the app's router. It may be given more than
// once; the functions run in order.
func WithRoutes(fn func(*router.Router)) Option {
	return func(a *App) { a.routes = append(a.routes, fn) }
}

// WithAssets sets the asset Resolver. Default: an empty manifest.
func WithAssets(r assets.Resolver) Option { return func(a *App) { a.assets = r } }

// WithImages sets the image Service. Default: images.New().
func WithImages(s images.Service) Option { return func(a *App) { a.images = s } }

// WithStorage sets the upload store. Default: disk under data/uploads.
func WithStorage(s StorageStore) Option { return func(a *App) { a.storage = s } }

// WithCache sets the cache. Default: a 64 MiB in-process LRU.
func WithCache(c Cache) Option { return func(a *App) { a.cache = c } }

// WithQuiver sets the job queue. Default: an in-process queue.
func WithQuiver(q Queue) Option { return func(a *App) { a.queue = q } }

// WithSessions sets the session store. Default: in process.
func WithSessions(s SessionStore) Option { return func(a *App) { a.sessions = s } }

// WithAuth sets the Authenticator. Default: every request is unauthenticated.
func WithAuth(au Authenticator) Option { return func(a *App) { a.auth = au } }

// WithPubSub sets the Live pub/sub Broker. Default: in process.
func WithPubSub(b Broker) Option { return func(a *App) { a.pubsub = b } }

// WithMailer sets the Mailer. Default: an in-process outbox that sends nothing.
func WithMailer(m Mailer) Option { return func(a *App) { a.mailer = m } }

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
	if a.assets == nil {
		a.assets = assets.NewFSResolver(noAssets{}, assets.Manifest{})
	}
	if a.images == nil {
		a.images = images.New()
	}
	if a.storage == nil {
		a.storage = newDiskStore(filepath.Join("data", "uploads"))
	}
	if a.cache == nil {
		a.cache = newMemoryCache(64 << 20)
	}
	if a.queue == nil {
		a.queue = newMemoryQueue(1024)
	}
	if a.sessions == nil {
		a.sessions = newMemorySessions()
	}
	if a.auth == nil {
		a.auth = noAuth{}
	}
	if a.pubsub == nil {
		a.pubsub = newMemoryBroker()
	}
	if a.mailer == nil {
		a.mailer = &outbox{}
	}
	a.router = router.New()
	for _, fn := range a.routes {
		fn(a.router)
	}
	a.router.Mount("/assets/", a.assets.Handler())
	a.router.Handle(http.MethodGet, client.Path(), client.Handler())
	return a
}

// Router returns the app's router, with the routes from WithRoutes, the
// asset handler mounted at /assets/, and the Live runtime.
func (a *App) Router() *router.Router { return a.router }

// Handler returns the app's HTTP handler.
func (a *App) Handler() http.Handler { return a.router }

// Live returns the handler of one Live page.
func Live(fn func() live.Component, opts ...live.Option) http.Handler {
	return live.New(fn, opts...)
}

// Registry collects the app's routes, subsystems, assets, images, and
// elements for AX.
func (a *App) Registry() *ax.Registry {
	reg := ax.NewRegistry(Version)
	for _, r := range a.router.Routes() {
		reg.AddRoute(ax.RouteInfo(r))
	}

	ad := a.assets.Describe()
	reg.SetSubsystem("assets", ax.SubsystemInfo{Provider: ad.Provider, Settings: ad.Settings})
	reg.SetAssets(ax.AssetsInspect{
		Transformers: ad.Transformers,
		CDN:          ad.CDN,
		Precompress:  ad.Precompress,
		SRI:          ad.SRI,
		Manifest:     ax.ManifestInspect{Entries: ad.ManifestEntries},
	})

	id := a.images.Describe()
	reg.SetSubsystem("images", ax.SubsystemInfo{Provider: id.Provider, Processor: id.Processor, Store: id.Store})
	reg.SetImages(imagesInspect(id))

	for name, s := range map[string]interface{ Describe() ax.SubsystemInfo }{
		"storage":  a.storage,
		"cache":    a.cache,
		"quiver":   a.queue,
		"sessions": a.sessions,
		"auth":     a.auth,
		"pubsub":   a.pubsub,
		"mailer":   a.mailer,
	} {
		reg.SetSubsystem(name, s.Describe())
	}

	for _, p := range a.elements {
		reg.AddElement(elementInspect(p))
	}
	return reg
}

// Inspect returns the fletch ax inspect document.
func (a *App) Inspect() ax.InspectReport { return a.Registry().Report() }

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
