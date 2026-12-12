package fletch

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"fletch.page/alpine"
	"fletch.page/audit"
	"fletch.page/auth"
	"fletch.page/ax"
	"fletch.page/images"
	"fletch.page/live"
	"fletch.page/nock"
	"fletch.page/pubsub"
	"fletch.page/quiver"
	"fletch.page/router"
	"fletch.page/storage"
)

// AdminHost is what MountAdmin hands a panel. sight.Host, from
// fletch.page/sight, is the same interface literal, so the two types
// are identical without either module importing the other.
type AdminHost = interface {
	NockDB() nock.DB
	AuditRecorder() audit.Recorder
	Authenticator() auth.Authenticator
	AlpineBundle() *alpine.Bundle
	Queue() quiver.Queue
	Store() storage.Store
	ImageService() images.Service
	Broker() pubsub.Broker
}

// AdminPanel is satisfied by *sight.Panel from fletch.page/sight.
type AdminPanel interface {
	Path() string
	Handler() http.Handler
	Adopt(AdminHost) error
}

// adminInfraPrefixes are the paths every host serves, which no panel or
// root panel subtree may take: probes, metrics, assets, and Fletch's own
// endpoints, including the Live and Alpine scripts panels load.
var adminInfraPrefixes = []string{"/healthz", "/readyz", "/metrics", "/assets", "/_fletch"}

func adminInfraPath(p string) bool {
	for _, prefix := range adminInfraPrefixes {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

type adminHost struct {
	a      *App
	alpine *alpine.Bundle
}

func (h adminHost) NockDB() nock.DB {
	if db := h.a.Nock(); db != nil {
		return db
	}
	return nil
}

func (h adminHost) AuditRecorder() audit.Recorder     { return h.a.auditRec }
func (h adminHost) Authenticator() auth.Authenticator { return h.a.Auth() }
func (h adminHost) AlpineBundle() *alpine.Bundle      { return h.alpine }
func (h adminHost) Queue() quiver.Queue               { return h.a.Quiver() }
func (h adminHost) Store() storage.Store              { return h.a.Storage() }
func (h adminHost) ImageService() images.Service      { return h.a.Images() }
func (h adminHost) Broker() pubsub.Broker             { return h.a.PubSub() }

// adminAlpine is the app's Alpine bundle, or, without WithAlpine, a
// CSP-build bundle that only admin panels load.
func (a *App) adminAlpine() *alpine.Bundle {
	if a.alpine != nil {
		return a.alpine
	}
	if a.adminBundle == nil {
		a.adminBundle = alpine.New()
		h := a.adminBundle.Handler()
		for _, p := range a.adminBundle.Paths() {
			a.router.Handle(http.MethodGet, p, h)
		}
	}
	return a.adminBundle
}

// MountAdmin mounts admin panels on the app. Each panel takes the app's
// Nock database, audit recorder, authenticator, Alpine bundle, job queue,
// storage, image service, and pub/sub broker unless it was given its own,
// and is served under its Path. A panel's Live sessions
// join the app's, so logout eviction (App.EvictLiveBinding) and graceful
// shutdown reach them. Configuration errors of
// every panel are returned together, before anything is mounted. A panel at
// "/" is refused, since it would cover the app's own routes; serve it on a
// host of its own with MountAdminHost. So is a panel under /healthz,
// /readyz, /metrics, /assets, or /_fletch.
func MountAdmin(a *App, panels ...AdminPanel) error {
	return mountAdmin(a, "MountAdmin", a.router, false, panels)
}

// MountAdminHost mounts admin panels as MountAdmin does, but only for
// requests whose host matches host, a pattern router.Host accepts such as
// "admin.platform.com". Other hosts do not reach the panels. The Alpine
// bundle and other infrastructure routes stay host-agnostic, so they reach
// the panel's host through host fallthrough (router.WithHostFallthrough).
// An invalid host pattern is returned as an error and nothing is mounted.
//
// A panel with sight.WithPath("/") serves the host's root: its overview at
// "/", its resources at /<slug>. It is mounted under its MountPrefixes
// rather than as a catch-all, so /healthz, /readyz, /metrics, /assets,
// /_fletch, and the app's other routes still reach the host; a resource
// whose slug would take one of those paths is an error.
func MountAdminHost(a *App, host string, panels ...AdminPanel) error {
	rt, err := hostRouter(a.router, host)
	if err != nil {
		return fmt.Errorf("fletch: MountAdminHost: %w", err)
	}
	return mountAdmin(a, "MountAdminHost", rt, true, panels)
}

func hostRouter(rt *router.Router, host string) (hr *router.Router, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%v", v)
		}
	}()
	return rt.Host(host), nil
}

type adminPrefixer interface{ MountPrefixes() []string }

func mountAdmin(a *App, fn string, rt *router.Router, hosted bool, panels []AdminPanel) error {
	var errs []error
	host := adminHost{a: a, alpine: a.adminAlpine()}
	seen := map[string]bool{}
	for _, p := range panels {
		if p == nil {
			errs = append(errs, fmt.Errorf("fletch: %s: nil panel", fn))
			continue
		}
		path := p.Path()
		switch {
		case path == "/" && !hosted:
			errs = append(errs, fmt.Errorf("fletch: %s: a panel at / would cover the app's routes; serve it on its own host with MountAdminHost", fn))
		case path == "/":
			if _, ok := p.(adminPrefixer); !ok {
				errs = append(errs, fmt.Errorf("fletch: %s: a panel at / must list its MountPrefixes", fn))
			}
		case a.publicConflict(path):
			errs = append(errs, fmt.Errorf("fletch: %s: panel path %s collides with a public file route", fn, path))
		case adminInfraPath(path):
			errs = append(errs, fmt.Errorf("fletch: %s: panel path %s collides with the app's infrastructure routes", fn, path))
		}
		if seen[path] {
			errs = append(errs, fmt.Errorf("fletch: %s: two panels at %s", fn, path))
		}
		seen[path] = true
		if err := p.Adopt(host); err != nil {
			errs = append(errs, err)
		}
	}
	for _, p := range panels {
		if p == nil || p.Path() != "/" || !hosted {
			continue
		}
		pp, ok := p.(adminPrefixer)
		if !ok {
			continue
		}
		for _, prefix := range pp.MountPrefixes() {
			if prefix == "/" {
				continue
			}
			if a.publicConflict(prefix) {
				errs = append(errs, fmt.Errorf("fletch: %s: the root panel's %s collides with a public file route", fn, prefix))
			}
			if adminInfraPath(prefix) {
				errs = append(errs, fmt.Errorf("fletch: %s: the root panel's %s collides with the app's infrastructure routes", fn, prefix))
			}
			if seen[prefix] {
				errs = append(errs, fmt.Errorf("fletch: %s: the root panel's %s collides with the panel at %s", fn, prefix, prefix))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, p := range panels {
		a.adminPanels = append(a.adminPanels, p)
		if pp, ok := p.(adminPrefixer); ok && p.Path() == "/" {
			if err := mountRootPanel(rt, pp.MountPrefixes(), p.Handler()); err != nil {
				return fmt.Errorf("fletch: %s: %w", fn, err)
			}
		} else {
			rt.Mount(p.Path(), p.Handler())
		}
		if lh, ok := p.(interface{ LiveHandlers() []*live.Handler }); ok {
			for _, h := range lh.LiveHandlers() {
				a.lives.add(h)
			}
		}
	}
	return nil
}

// mountRootPanel serves a root panel's overview at exactly "/" and its
// subtrees under their prefixes, leaving every other path to the routes the
// host falls through to.
func mountRootPanel(rt *router.Router, prefixes []string, h http.Handler) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%v", v)
		}
	}()
	for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
		rt.Handle(m, "/", h)
	}
	for _, prefix := range prefixes {
		if prefix != "/" {
			rt.Mount(prefix, h)
		}
	}
	return nil
}

// adminInspect describes the mounted panels. A panel without InspectJSON
// is listed by its path only.
func adminInspect(panels []AdminPanel) []ax.AdminPanelInspect {
	out := make([]ax.AdminPanelInspect, 0, len(panels))
	for _, p := range panels {
		pi := ax.AdminPanelInspect{Path: p.Path()}
		if ins, ok := p.(interface{ InspectJSON() ([]byte, error) }); ok {
			if b, err := ins.InspectJSON(); err == nil {
				var got ax.AdminPanelInspect
				if json.Unmarshal(b, &got) == nil {
					pi = got
				}
			}
		}
		out = append(out, pi)
	}
	return out
}
