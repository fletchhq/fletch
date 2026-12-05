package admin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/admin/internal/assets"
	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/live/client"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/storage"
)

// Host is what a framework hands a panel when it mounts it. fletch.AdminHost
// is the same interface literal, so the two types are identical while
// neither module imports the other.
type Host = interface {
	NockDB() nock.DB
	AuditRecorder() audit.Recorder
	Authenticator() auth.Authenticator
	AlpineBundle() *alpine.Bundle
	Queue() quiver.Queue
	Store() storage.Store
	ImageService() images.Service
	Broker() pubsub.Broker
}

// Panel is one admin panel: its own path, access permission, navigation,
// resources, brand, and Live endpoints.
type Panel struct {
	id, path   string
	prefix     string
	brand      Brand
	theme      Theme
	auth       auth.Authenticator
	subjectFn  func(ctx context.Context, userID string) (rbac.Subject, error)
	subjectTTL time.Duration
	policy     *rbac.Policy
	access     rbac.Permission
	loginURL   string
	db         nock.DB
	txFn       func(ctx context.Context, fn func(ctx context.Context, tx any) error) error
	rec        audit.Recorder
	txRec      func(tx any) audit.Recorder
	alpine     *alpine.Bundle
	csrfToken  func(*http.Request) string
	csrfCustom bool
	csrfSecret []byte
	secure     bool
	hosted     bool
	liveOpts   []live.Option
	tz         *time.Location
	markdown   func(ctx context.Context, src string) (crest.Component, error)
	money      func(minor int64, code string) string
	icons      fs.FS
	groups     []NavGroup
	state      StateStore
	queue      quiver.Queue
	store      storage.Store
	images     images.Service
	broker     pubsub.Broker
	uploadKey  []byte
	exportMax  int
	bulkMax    int
	imp        *auth.Impersonation
	defErrs    []error

	mu         sync.Mutex
	resources  []resourceRT
	bySlug     map[string]resourceRT
	handler    http.Handler
	authed     http.Handler
	files      assets.Server
	styles     []string
	script     string
	sprite     string
	indexLive  *live.Handler
	formLive   *live.Handler
	detailLive *live.Handler
	queueUsed  bool
	subjects   subjectCache
	badges     badgeCache
	flashes    flashStore

	widgets     []*Metric
	widgetCache widgetCache
	clock       func() time.Time
	pages       []*pageDef
	dashLive    *live.Handler
	searchLive  *live.Handler
	searchRate  rateLimiter
	impExit     http.Handler
	impDenied   http.Handler
}

// PanelOption configures a Panel.
type PanelOption func(*Panel)

var panelIDRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// New defines a panel. It does no I/O; Register and mounting report every
// configuration error.
func New(id string, opts ...PanelOption) *Panel {
	p := &Panel{
		id: id, path: "/" + id, access: rbac.Permission(id + ":access"),
		subjectTTL: 30 * time.Second, tz: time.UTC, secure: true,
		csrfToken: auth.CSRFTokenFromRequest, bySlug: map[string]resourceRT{},
		exportMax: 100000, bulkMax: 500,
	}
	if !panelIDRE.MatchString(id) {
		p.defErrs = append(p.defErrs, fmt.Errorf("panel id %q must match [a-z][a-z0-9-]*", id))
	}
	for _, o := range opts {
		o(p)
	}
	p.prefix = strings.TrimSuffix(p.path, "/")
	p.subjects.ttl = p.subjectTTL
	p.badges.ttl = 30 * time.Second
	return p
}

// WithPath sets the mount prefix, such as /partners. Default "/" + id.
// "/" serves the panel at the root of a host of its own, under
// fletch.MountAdminHost; fletch.MountAdmin refuses it, since the panel
// would cover the app's routes.
func WithPath(prefix string) PanelOption {
	return func(p *Panel) {
		prefix = "/" + strings.Trim(prefix, "/")
		if strings.ContainsAny(prefix, "?#%\\ ") || strings.Contains(prefix, "//") {
			p.defErrs = append(p.defErrs, fmt.Errorf("panel path %q is not a clean path", prefix))
		}
		p.path = prefix
	}
}

// WithBrand sets the panel's name, logo, favicon, and home link.
func WithBrand(b Brand) PanelOption { return func(p *Panel) { p.brand = b } }

// WithTheme overrides the panel's design tokens and color scheme.
func WithTheme(t Theme) PanelOption { return func(p *Panel) { p.theme = t } }

// WithAuth identifies callers. Under fletch.MountAdmin it defaults to the
// app's authenticator.
func WithAuth(a auth.Authenticator) PanelOption { return func(p *Panel) { p.auth = a } }

// WithSubject maps an authenticated user to roles and attributes. Required.
func WithSubject(fn func(ctx context.Context, userID string) (rbac.Subject, error)) PanelOption {
	return func(p *Panel) { p.subjectFn = fn }
}

// WithSubjectTTL sets how long a resolved subject is reused; Live events
// re-resolve after it. Default 30s.
func WithSubjectTTL(d time.Duration) PanelOption { return func(p *Panel) { p.subjectTTL = d } }

// WithPolicy sets the rbac policy every check runs through. Required.
func WithPolicy(pol *rbac.Policy) PanelOption { return func(p *Panel) { p.policy = pol } }

// WithAccess sets the permission needed to use the panel at all. Default
// "<id>:access".
func WithAccess(perm rbac.Permission) PanelOption { return func(p *Panel) { p.access = perm } }

// WithLoginURL redirects unauthenticated page requests to
// url?next=<path>; other requests get 401.
func WithLoginURL(url string) PanelOption { return func(p *Panel) { p.loginURL = url } }

// WithDB is the database NockRepo resources use and the default
// transaction runner.
func WithDB(db nock.DB) PanelOption { return func(p *Panel) { p.db = db } }

// WithTx sets a custom transaction runner, such as pgx.BeginFunc.
func WithTx(fn func(ctx context.Context, fn func(ctx context.Context, tx any) error) error) PanelOption {
	return func(p *Panel) { p.txFn = fn }
}

// WithAudit records events after commit.
func WithAudit(r audit.Recorder) PanelOption { return func(p *Panel) { p.rec = r } }

// WithTxAudit records events inside the write's transaction, so a write and
// its audit event commit or roll back together.
func WithTxAudit(fn func(tx any) audit.Recorder) PanelOption { return func(p *Panel) { p.txRec = fn } }

// WithAlpine serves pages with this Alpine bundle's CSP build.
func WithAlpine(b *alpine.Bundle) PanelOption { return func(p *Panel) { p.alpine = b } }

// WithCSRFToken tells the panel the request's CSRF token, for apps with
// their own CSRF middleware. Default auth.CSRFTokenFromRequest.
func WithCSRFToken(fn func(*http.Request) string) PanelOption {
	return func(p *Panel) { p.csrfToken, p.csrfCustom = fn, true }
}

// WithCSRFSecret installs auth.CSRF inside a standalone panel.
func WithCSRFSecret(secret []byte) PanelOption {
	return func(p *Panel) { p.csrfSecret = append([]byte(nil), secret...) }
}

// WithSecureHeaders turns the panel's own strict security headers and CSP
// on or off. Default on for standalone panels; fletch.MountAdmin leaves
// headers to the app.
func WithSecureHeaders(on bool) PanelOption { return func(p *Panel) { p.secure = on } }

// WithLiveOptions passes options to every Live handler of the panel.
func WithLiveOptions(opts ...live.Option) PanelOption {
	return func(p *Panel) { p.liveOpts = append(p.liveOpts, opts...) }
}

// WithState sets where the panel keeps saved views, column choices, action
// runs, and uploads. Default NockState over WithDB's database (add Tables
// to its schema), else MemoryState.
func WithState(s StateStore) PanelOption { return func(p *Panel) { p.state = s } }

// WithTimeZone sets the zone dates are shown and entered in. Default UTC.
func WithTimeZone(loc *time.Location) PanelOption { return func(p *Panel) { p.tz = loc } }

// WithMarkdown renders Markdown fields. The renderer must sanitize its
// output; without one, Markdown shows as escaped text.
func WithMarkdown(fn func(ctx context.Context, src string) (crest.Component, error)) PanelOption {
	return func(p *Panel) { p.markdown = fn }
}

// WithMoneyFormat replaces the en-US money display.
func WithMoneyFormat(fn func(minor int64, code string) string) PanelOption {
	return func(p *Panel) { p.money = fn }
}

// WithIcons adds SVG <symbol> elements (id="i-<name>") to the icon sprite
// from every .svg file in fsys.
func WithIcons(fsys fs.FS) PanelOption { return func(p *Panel) { p.icons = fsys } }

// WithNav declares sidebar groups and their order.
func WithNav(groups ...NavGroup) PanelOption {
	return func(p *Panel) { p.groups = append(p.groups, groups...) }
}

// WithQueue runs queued actions and Enqueue on q. The panel adds
// RunMiddleware to q when it starts serving. Default from the host.
func WithQueue(q quiver.Queue) PanelOption { return func(p *Panel) { p.queue = q } }

// WithStorage keeps File and Image uploads in s. Default from the host.
func WithStorage(s storage.Store) PanelOption { return func(p *Panel) { p.store = s } }

// WithImages renders Image thumbnails through s. Without it, thumbnails are
// the stored image, served by the panel after a view check.
func WithImages(s images.Service) PanelOption { return func(p *Panel) { p.images = s } }

// WithBroker publishes queued-run progress on b, so every node's views see
// it. With no broker, or a memory broker on several nodes, views poll the
// StateStore instead. Default from the host.
func WithBroker(b pubsub.Broker) PanelOption { return func(p *Panel) { p.broker = b } }

// WithUploadKey signs upload tokens. Nodes behind one load balancer need the
// same key; the default is random per process.
func WithUploadKey(key []byte) PanelOption {
	return func(p *Panel) {
		if len(key) < 32 {
			p.defErrs = append(p.defErrs, errors.New("WithUploadKey needs at least 32 bytes"))
		}
		p.uploadKey = append([]byte(nil), key...)
	}
}

// WithExportLimit caps the rows of one CSV export. Default 100000.
func WithExportLimit(n int) PanelOption { return func(p *Panel) { p.exportMax = n } }

// WithBulkLimit caps the rows of one synchronous bulk action; bigger sets
// need a queued action. Default 500.
func WithBulkLimit(n int) PanelOption { return func(p *Panel) { p.bulkMax = n } }

// WithImpersonation serves POST <Path>/_impersonation/exit, which ends
// the caller's impersonation with im.Stop, and puts its button in the
// banner every panel page shows while an admin impersonates a user. The
// exit needs the CSRF token but not the panel permission, since the
// impersonated user often lacks it. Start impersonations from your own
// action or handler with im.Start; ImpersonationAudit records them.
func WithImpersonation(im *auth.Impersonation) PanelOption {
	return func(p *Panel) { p.imp = im }
}

// ImpersonationExitPath is where WithImpersonation serves the exit, such
// as /admin/_impersonation/exit, for an app layout's own exit button. It
// is "" without WithImpersonation.
func (p *Panel) ImpersonationExitPath() string {
	if p.imp == nil {
		return ""
	}
	return p.prefix + impersonationExit
}

// State returns the panel's StateStore; nil until Handler, Mount, or
// fletch.MountAdmin has built the panel.
func (p *Panel) State() StateStore {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

// ID returns the panel id.
func (p *Panel) ID() string { return p.id }

// Path returns the mount prefix, such as /admin, or "/" for a root panel.
func (p *Panel) Path() string { return p.path }

// MountPrefixes lists the path prefixes the panel answers under: Path for
// a panel below the root; for a root panel, "/" (the overview, matched
// exactly) and one prefix per subtree: /_assets, /_search, /_upload,
// /pages, and /<slug> for each resource. A host router mounts these in
// place of a catch-all, so the host's other paths, such as /healthz, reach
// the app. It is complete once the panel is registered.
func (p *Panel) MountPrefixes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.prefix != "" {
		return []string{p.path}
	}
	out := []string{"/", "/_assets", "/_search", "/_upload", "/pages"}
	if p.imp != nil {
		out = append(out, "/_impersonation")
	}
	for _, rt := range p.resources {
		out = append(out, "/"+rt.info().slug)
	}
	return out
}

// Register adds resources. It returns every definition error at once.
func (p *Panel) Register(items ...Registrable) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handler != nil {
		return errors.New("admin: Register after the panel started serving")
	}
	var errs []error
	for _, it := range items {
		if it == nil {
			errs = append(errs, errors.New("nil resource"))
			continue
		}
		rt, err := it.register(p)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if rt == nil {
			continue
		}
		slug := rt.info().slug
		if _, dup := p.bySlug[slug]; dup {
			errs = append(errs, fmt.Errorf("resource %q is registered twice", slug))
			continue
		}
		p.bySlug[slug] = rt
		p.resources = append(p.resources, rt)
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("admin: panel %q: %w", p.id, err)
	}
	return nil
}

// Adopt fills services the panel was not given from h and checks the
// panel's configuration. fletch.MountAdmin calls it.
func (p *Panel) Adopt(h Host) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hosted = true
	if h != nil {
		if p.db == nil {
			p.db = h.NockDB()
		}
		if p.rec == nil {
			p.rec = h.AuditRecorder()
		}
		if p.auth == nil {
			p.auth = h.Authenticator()
		}
		if p.alpine == nil {
			p.alpine = h.AlpineBundle()
		}
		if p.queue == nil {
			p.queue = h.Queue()
		}
		if p.store == nil {
			p.store = h.Store()
		}
		if p.images == nil {
			p.images = h.ImageService()
		}
		if p.broker == nil {
			p.broker = h.Broker()
		}
	}
	return p.validate()
}

func (p *Panel) validate() error {
	errs := slices.Clone(p.defErrs)
	if p.policy == nil {
		errs = append(errs, errors.New("WithPolicy is required"))
	}
	if p.subjectFn == nil {
		errs = append(errs, errors.New("WithSubject is required"))
	}
	if p.auth == nil {
		errs = append(errs, errors.New("no authenticator: pass WithAuth or mount with fletch.MountAdmin"))
	}
	if p.txRec != nil && !p.hasTx() {
		errs = append(errs, errors.New("WithTxAudit needs WithDB or WithTx"))
	}
	if !p.hosted && p.csrfSecret == nil && !p.csrfCustom {
		errs = append(errs, errors.New("a standalone panel needs WithCSRFSecret, or WithCSRFToken from your own CSRF middleware"))
	}
	if p.tz == nil {
		errs = append(errs, errors.New("WithTimeZone(nil)"))
	}
	if err := p.theme.validate(); err != nil {
		errs = append(errs, err)
	}
	if p.exportMax < 1 || p.bulkMax < 1 {
		errs = append(errs, errors.New("WithExportLimit and WithBulkLimit need a positive limit"))
	}
	for _, rt := range p.resources {
		errs = append(errs, rt.check(p)...)
		if rt.info().requireTxAudit && p.txRec == nil {
			errs = append(errs, fmt.Errorf("resource %q requires WithTxAudit", rt.info().slug))
		}
		for _, key := range rt.info().txActions {
			if !p.hasTx() {
				errs = append(errs, fmt.Errorf("resource %q: action %q is Transactional but the panel has no WithDB or WithTx", rt.info().slug, key))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("admin: panel %q: %w", p.id, err)
	}
	return nil
}

// Handler serves the panel under Path. It panics when the panel is
// misconfigured; Adopt reports the same errors as a value.
func (p *Panel) Handler() http.Handler {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.handler != nil {
		return p.handler
	}
	if err := p.validate(); err != nil {
		panic(err)
	}
	h, err := p.build()
	if err != nil {
		panic(fmt.Errorf("admin: panel %q: %w", p.id, err))
	}
	p.handler = h
	return h
}

// Route is a prefix and its handler, for mounting a panel on any mux.
type Route struct {
	Prefix  string
	Handler http.Handler
}

// Routes returns the panel's routes plus the Alpine and Live client scripts
// it loads, for a standalone http.ServeMux. For several panels on one mux
// use Mount, which registers the shared scripts once.
func (p *Panel) Routes() []Route {
	h := p.Handler()
	out := []Route{{Prefix: p.path, Handler: h}, {Prefix: p.prefix + "/", Handler: h}, {Prefix: client.Path(), Handler: client.Handler()}}
	if p.prefix == "" {
		out = out[1:]
	}
	ah := p.alpineBundle().Handler()
	for _, path := range p.alpineBundle().Paths() {
		out = append(out, Route{Prefix: path, Handler: ah})
	}
	return out
}

// Mount serves standalone panels on mux: each under its Path, plus the Live
// and Alpine scripts they load, registered once however many panels share
// them. It reports every panel's configuration error, and two panels on one
// path, before it registers anything.
func Mount(mux *http.ServeMux, panels ...*Panel) error {
	var errs []error
	paths := map[string]bool{}
	for _, p := range panels {
		if p == nil {
			errs = append(errs, errors.New("admin: Mount: nil panel"))
			continue
		}
		if paths[p.path] {
			errs = append(errs, fmt.Errorf("admin: Mount: two panels at %s", p.path))
		}
		paths[p.path] = true
		p.mu.Lock()
		err := p.validate()
		p.mu.Unlock()
		if err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, p := range panels {
		for _, rt := range p.Routes() {
			if !seen[rt.Prefix] {
				seen[rt.Prefix] = true
				mux.Handle(rt.Prefix, rt.Handler)
			}
		}
	}
	return nil
}

// Mount serves the panel and its scripts on a Fletch router.
func (p *Panel) Mount(r *router.Router) {
	r.Mount(p.path, p.Handler())
	r.Handle(http.MethodGet, client.Path(), client.Handler())
	ah := p.alpineBundle().Handler()
	for _, path := range p.alpineBundle().Paths() {
		r.Handle(http.MethodGet, path, ah)
	}
}

var defaultAlpine = sync.OnceValue(func() *alpine.Bundle { return alpine.New() })

func (p *Panel) alpineBundle() *alpine.Bundle {
	if p.alpine != nil {
		return p.alpine
	}
	return defaultAlpine()
}

// Permissions lists every permission the panel checks, sorted, so apps can
// seed roles.
func (p *Panel) Permissions() []rbac.Permission {
	p.mu.Lock()
	defer p.mu.Unlock()
	perms := []rbac.Permission{p.access}
	for _, rt := range p.resources {
		perms = append(perms, rt.permissions()...)
	}
	for _, d := range p.pages {
		if d.meta.can != "" {
			perms = append(perms, d.meta.can)
		}
	}
	for _, m := range p.widgets {
		if m.can != "" {
			perms = append(perms, m.can)
		}
	}
	sort.Slice(perms, func(i, j int) bool { return perms[i] < perms[j] })
	return slices.Compact(perms)
}
