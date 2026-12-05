// Package platform is one Fletch app that serves every multi-domain pattern
// at once:
//
//   - two static brands, brand-a.test and brand-b.test, each with its own
//     asset bundle (fletch.SiteAssets plus a per-host /assets/ mount);
//   - a staff back office on admin.platform.test (fletch.MountAdminHost);
//   - tenant storefronts on {site}.platform.test, linked with AbsURL;
//   - customer-owned domains on the "*" host group, served only while the
//     domains resolver says they are active, with Caddy's on-demand TLS ask
//     at /_fletch/tls/ask;
//   - sign-in on auth.platform.test handed off to a customer domain or the
//     admin host with auth/handoff, which starts a host-only session there.
//
// The app trusts X-Forwarded-Proto from private-network proxies only.
package platform

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/admin"
	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/auth/handoff"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/domains"
	"github.com/fletchhq/fletch/router"
)

// The hosts the platform serves itself.
const (
	BrandA    = "brand-a.test"
	BrandB    = "brand-b.test"
	AdminHost = "admin.platform.test"
	AuthHost  = "auth.platform.test"
	Zone      = "platform.test"
)

// Route names used with AbsURL.
const (
	routeTenantHome    = "tenant.home"
	routeTenantProduct = "tenant.product"
	routeLogin         = "auth.login"
)

//go:embed static
var static embed.FS

type user struct {
	Name   string
	Tenant string
	Staff  bool
}

// Demo accounts. A real app signs users in through OAuth or OIDC on
// AuthHost and then calls the same handoff.
var users = map[string]user{
	"ann": {Name: "Ann", Staff: true},
	"bob": {Name: "Bob", Tenant: "t-shop"},
	"cy":  {Name: "Cy", Tenant: "t-globex"},
}

// Tenants are the storefronts served on <site>.platform.test.
var Tenants = map[string]string{
	"acme":   "Acme Outfitters",
	"globex": "Globex",
}

// Config holds the secrets and the domain store.
type Config struct {
	// Domains holds the customer-owned domains.
	Domains domains.Store
	// AskToken guards /_fletch/tls/ask; Caddy sends it as X-Ship-Ask-Token.
	AskToken string
	// HandoffSecret signs handoff tokens; SessionSecret signs session
	// cookies; CSRFSecret signs CSRF tokens. Each is at least 32 bytes.
	HandoffSecret, SessionSecret, CSRFSecret []byte
	// Scheme is the scheme of built links, "https" (default) or "http"
	// for a local run without TLS.
	Scheme string
}

// Platform is the built app and the parts tests and main reach into.
type Platform struct {
	App      *fletch.App
	Resolver *domains.Resolver
	Handoff  *handoff.Manager
	Sessions *auth.SessionCookie
}

// New builds the app.
func New(cfg Config) (*Platform, error) {
	if cfg.Domains == nil || cfg.AskToken == "" {
		return nil, errors.New("platform: Domains and AskToken are required")
	}
	if cfg.Scheme == "" {
		cfg.Scheme = "https"
	}
	p := &Platform{Resolver: domains.NewResolver(cfg.Domains)}

	var err error
	p.Sessions, err = auth.NewSessionCookie(auth.MemorySessions(), cfg.SessionSecret, auth.WithSecure(cfg.Scheme == "https"))
	if err != nil {
		return nil, err
	}
	p.Handoff, err = handoff.New(cfg.HandoffSecret, handoff.NewMemoryStore(),
		handoff.WithScheme(cfg.Scheme), handoff.WithAllowHost(p.handoffTarget))
	if err != nil {
		return nil, err
	}
	csrf, err := fletch.CSRF(cfg.CSRFSecret)
	if err != nil {
		return nil, err
	}
	platformAssets, err := bundle("platform")
	if err != nil {
		return nil, err
	}
	brandA, err := bundle("brand-a")
	if err != nil {
		return nil, err
	}
	brandB, err := bundle("brand-b")
	if err != nil {
		return nil, err
	}

	app := fletch.New(
		fletch.WithAuth(p.Sessions),
		fletch.WithAssets(platformAssets),
		fletch.WithRouterOptions(
			router.WithForwarded(router.PrivateRanges, router.WithForwardedProto()),
			router.WithURLScheme(cfg.Scheme),
		),
	)
	p.App = app
	app.Use(csrf)
	app.Use(fletch.SiteAssets(map[string]assets.Resolver{BrandA: brandA, BrandB: brandB}, nil))
	rt := app.Router()

	rt.Handle(http.MethodGet, "/_fletch/tls/ask", domains.AskHandler(p.Resolver,
		domains.WithAskToken(cfg.AskToken), domains.WithAllowHost(platformHost)))

	for host, res := range map[string]assets.Resolver{BrandA: brandA, BrandB: brandB} {
		g := rt.Host(host)
		g.Mount("/assets/", res.Handler())
		g.Handle(http.MethodGet, "/", http.HandlerFunc(brandHome))
	}

	a := rt.Host(AuthHost)
	a.Handle(http.MethodGet, "/login", http.HandlerFunc(p.loginForm), router.WithName(routeLogin))
	a.Handle(http.MethodPost, "/login", http.HandlerFunc(p.login))

	site := rt.Host("{site:[a-z0-9-]{2,40}}." + Zone)
	site.Handle(http.MethodGet, "/", http.HandlerFunc(p.tenantHome), router.WithName(routeTenantHome))
	site.Handle(http.MethodGet, "/products/{id}", http.HandlerFunc(p.tenantProduct), router.WithName(routeTenantProduct))

	custom := rt.Host("*", p.Resolver.Middleware())
	custom.Handle(http.MethodGet, handoff.DefaultPath, p.Handoff.Handler(p.startSession))
	custom.Handle(http.MethodGet, "/", http.HandlerFunc(p.customHome))
	custom.Handle(http.MethodGet, "/account", http.HandlerFunc(p.account))

	rt.Host(AdminHost).Handle(http.MethodGet, handoff.DefaultPath, p.Handoff.Handler(p.startSession))
	pol, err := rbac.NewPolicy(rbac.Role{Name: "staff", Permissions: []rbac.Permission{"*"}})
	if err != nil {
		return nil, err
	}
	panel := admin.New("staff",
		admin.WithPath("/admin"),
		admin.WithPolicy(pol),
		admin.WithLoginURL(p.loginURL(AdminHost, "/admin")),
		admin.WithSubject(func(_ context.Context, id string) (rbac.Subject, error) {
			if u, ok := users[id]; ok && u.Staff {
				return rbac.Subject{ID: id, Roles: []string{"staff"}, Attrs: map[string]any{"name": u.Name}}, nil
			}
			return rbac.Subject{ID: id}, nil
		}),
	)
	if err := fletch.MountAdminHost(app, AdminHost, panel); err != nil {
		return nil, err
	}
	return p, nil
}

// bundle is the asset resolver of one site's prebuilt files in static/.
func bundle(site string) (assets.Resolver, error) {
	sub, err := fs.Sub(static, "static/"+site)
	if err != nil {
		return nil, err
	}
	files, err := fs.Glob(sub, "site.*.css")
	if err != nil || len(files) != 1 {
		return nil, fmt.Errorf("platform: %s: want one site.*.css, got %v (%v)", site, files, err)
	}
	return assets.NewFSResolver(sub, assets.Manifest{Entries: map[string]assets.Asset{
		"site.css": {Logical: "site.css", URL: "/assets/" + files[0]},
	}}), nil
}

// platformHost reports whether the ask endpoint should approve host without
// a domain row: the platform's own hosts and its tenant subdomains.
func platformHost(host string) bool {
	switch host {
	case BrandA, BrandB, AdminHost, AuthHost:
		return true
	}
	site, ok := strings.CutSuffix(host, "."+Zone)
	_, tenant := Tenants[site]
	return ok && tenant
}

// handoffTarget is the handoff's host check, made when a token is issued
// and again when it is redeemed: the admin host, or a customer domain that
// is still serving.
func (p *Platform) handoffTarget(ctx context.Context, host string) bool {
	if host == AdminHost {
		return true
	}
	d, err := p.Resolver.Resolve(ctx, host)
	return err == nil && d.Serving()
}

func (p *Platform) loginURL(site, returnTo string) string {
	u, err := p.App.Router().AbsURL(routeLogin)
	if err != nil {
		panic(err)
	}
	return u + "?" + url.Values{"site": {site}, "return_to": {returnTo}}.Encode()
}

var page = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>{{.Title}}</title>
<link rel="stylesheet" href="{{.CSS}}"></head>
<body><h1>{{.Title}}</h1>{{range .Lines}}<p>{{.}}</p>{{end}}
{{range .Links}}<p><a href="{{.URL}}">{{.Text}}</a></p>{{end}}
{{with .Form}}<form method="post" action="/login">
<input type="hidden" name="_csrf" value="{{.CSRF}}">
<input type="hidden" name="site" value="{{.Site}}">
<input type="hidden" name="return_to" value="{{.ReturnTo}}">
<label>User <input name="user" autocomplete="username"></label>
<button>Sign in</button></form>{{end}}
</body></html>
`))

type link struct{ URL, Text string }

type loginForm struct{ CSRF, Site, ReturnTo string }

type view struct {
	Title string
	Lines []string
	Links []link
	Form  *loginForm
	CSS   string
}

func render(w http.ResponseWriter, r *http.Request, status int, v view) {
	v.CSS = crest.AssetURL(r.Context(), "site.css")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = page.Execute(w, v)
}

func brandHome(w http.ResponseWriter, r *http.Request) {
	host, _ := router.NormalizeHost(r.Host)
	title := map[string]string{BrandA: "Brand A", BrandB: "Brand B"}[host]
	render(w, r, http.StatusOK, view{Title: title, Lines: []string{"Served on " + host + "."}})
}

func (p *Platform) tenantHome(w http.ResponseWriter, r *http.Request) {
	site := r.PathValue("site")
	name, ok := Tenants[site]
	if !ok {
		http.NotFound(w, r)
		return
	}
	var links []link
	for _, id := range []string{"1", "2"} {
		u, err := p.App.Router().AbsURL(routeTenantProduct, "site", site, "id", id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		links = append(links, link{URL: u, Text: "Product " + id})
	}
	scheme := "untrusted"
	if proto, ok := router.TrustedProto(r); ok {
		scheme = proto
	}
	render(w, r, http.StatusOK, view{
		Title: name,
		Lines: []string{"Tenant " + site + ".", "Forwarded scheme: " + scheme + "."},
		Links: links,
	})
}

func (p *Platform) tenantProduct(w http.ResponseWriter, r *http.Request) {
	name, ok := Tenants[r.PathValue("site")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	render(w, r, http.StatusOK, view{Title: name + ": product " + r.PathValue("id")})
}

func (p *Platform) customHome(w http.ResponseWriter, r *http.Request) {
	d, _ := domains.FromContext(r.Context())
	render(w, r, http.StatusOK, view{
		Title: "Shop on " + d.Host,
		Lines: []string{"Tenant " + d.TenantID + "."},
		Links: []link{{URL: p.loginURL(r.Host, "/account"), Text: "Sign in"}},
	})
}

func (p *Platform) account(w http.ResponseWriter, r *http.Request) {
	d, _ := domains.FromContext(r.Context())
	sess, err := p.Sessions.AuthenticateSession(r)
	if err != nil || sess.Data["tenant"] != d.TenantID {
		http.Redirect(w, r, p.loginURL(r.Host, "/account"), http.StatusSeeOther)
		return
	}
	render(w, r, http.StatusOK, view{
		Title: "Account",
		Lines: []string{"Signed in as " + sess.Data["name"] + " on " + d.Host + "."},
	})
}

func (p *Platform) loginForm(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	render(w, r, http.StatusOK, view{Title: "Sign in", Form: &loginForm{
		CSRF: auth.CSRFTokenFromRequest(r), Site: q.Get("site"), ReturnTo: q.Get("return_to"),
	}})
}

// login stands in for an OAuth or OIDC callback: once the user is known it
// hands them off to the host they came from, if they may sign in there.
func (p *Platform) login(w http.ResponseWriter, r *http.Request) {
	u, ok := users[r.PostFormValue("user")]
	if !ok {
		render(w, r, http.StatusUnauthorized, view{Title: "Unknown user"})
		return
	}
	site := r.PostFormValue("site")
	host, ok := router.NormalizeHost(site)
	if !ok || !p.mayEnter(r.Context(), u, host) {
		render(w, r, http.StatusForbidden, view{Title: "You cannot sign in to " + site})
		return
	}
	to, err := p.Handoff.Issue(r.Context(), handoff.IssueRequest{
		Subject:    r.PostFormValue("user"),
		TenantID:   u.Tenant,
		TargetHost: site,
		ReturnTo:   r.PostFormValue("return_to"),
		Data:       map[string]string{"name": u.Name, "tenant": u.Tenant},
	})
	switch {
	case errors.Is(err, handoff.ErrUnsafeRedirect):
		render(w, r, http.StatusBadRequest, view{Title: "Bad return path"})
	case errors.Is(err, handoff.ErrHostNotAllowed):
		render(w, r, http.StatusForbidden, view{Title: "You cannot sign in to " + site})
	case err != nil:
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	default:
		http.Redirect(w, r, to, http.StatusSeeOther)
	}
}

// mayEnter reports whether u may sign in on host: staff on the admin host,
// a tenant's users on that tenant's serving domains.
func (p *Platform) mayEnter(ctx context.Context, u user, host string) bool {
	if host == AdminHost {
		return u.Staff
	}
	d, err := p.Resolver.Resolve(ctx, host)
	return err == nil && d.Serving() && u.Tenant != "" && d.TenantID == u.Tenant
}

// startSession finishes a handoff: a host-only session on the host the
// token was redeemed on. On a customer domain the token's tenant must own
// the domain.
func (p *Platform) startSession(w http.ResponseWriter, r *http.Request, c handoff.Claims) error {
	if d, ok := domains.FromContext(r.Context()); ok && d.TenantID != c.TenantID {
		return handoff.ErrHostNotAllowed
	}
	return p.Sessions.Login(w, r, c.Subject, c.Data)
}

// DemoDomains are customer domains in each lifecycle state that matters to
// serving: two active ones of different tenants, one waiting for DNS, and
// one suspended.
func DemoDomains(now time.Time) []domains.Domain {
	return []domains.Domain{
		{Host: "custom.shop.test", TenantID: "t-shop", State: domains.StateActive, CreatedAt: now, VerifiedAt: now},
		{Host: "www.globex-store.test", TenantID: "t-globex", State: domains.StateActive, CreatedAt: now, VerifiedAt: now},
		{Host: "pending.shop.test", TenantID: "t-shop", State: domains.StatePendingDNS, CreatedAt: now},
		{Host: "banned.shop.test", TenantID: "t-shop", State: domains.StateSuspended, CreatedAt: now, VerifiedAt: now},
	}
}
