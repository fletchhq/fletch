package fletch

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/fletchhq/fletch/alpine"
	"github.com/fletchhq/fletch/audit"
	"github.com/fletchhq/fletch/auth"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/live"
	"github.com/fletchhq/fletch/nock"
	"github.com/fletchhq/fletch/pubsub"
	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/router"
	"github.com/fletchhq/fletch/storage"
)

// AdminHost is what MountAdmin hands a panel. admin.Host is the same
// interface literal, so the two types are identical without either module
// importing the other.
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

// AdminPanel is satisfied by *admin.Panel from github.com/fletchhq/fletch/admin.
type AdminPanel interface {
	Path() string
	Handler() http.Handler
	Adopt(AdminHost) error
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
// every panel are returned together, before anything is mounted.
func MountAdmin(a *App, panels ...AdminPanel) error {
	return mountAdmin(a, "MountAdmin", a.router, panels)
}

// MountAdminHost mounts admin panels as MountAdmin does, but only for
// requests whose host matches host, a pattern router.Host accepts such as
// "admin.platform.com". Other hosts do not reach the panels. The Alpine
// bundle and other infrastructure routes stay host-agnostic, so they reach
// the panel's host through host fallthrough (router.WithHostFallthrough).
// An invalid host pattern is returned as an error and nothing is mounted.
func MountAdminHost(a *App, host string, panels ...AdminPanel) error {
	rt, err := hostRouter(a.router, host)
	if err != nil {
		return fmt.Errorf("fletch: MountAdminHost: %w", err)
	}
	return mountAdmin(a, "MountAdminHost", rt, panels)
}

func hostRouter(rt *router.Router, host string) (hr *router.Router, err error) {
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("%v", v)
		}
	}()
	return rt.Host(host), nil
}

func mountAdmin(a *App, fn string, rt *router.Router, panels []AdminPanel) error {
	var errs []error
	host := adminHost{a: a, alpine: a.adminAlpine()}
	seen := map[string]bool{}
	for _, p := range panels {
		if p == nil {
			errs = append(errs, fmt.Errorf("fletch: %s: nil panel", fn))
			continue
		}
		if seen[p.Path()] {
			errs = append(errs, fmt.Errorf("fletch: %s: two panels at %s", fn, p.Path()))
		}
		seen[p.Path()] = true
		if err := p.Adopt(host); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for _, p := range panels {
		a.adminPanels = append(a.adminPanels, p)
		rt.Mount(p.Path(), p.Handler())
		if lh, ok := p.(interface{ LiveHandlers() []*live.Handler }); ok {
			for _, h := range lh.LiveHandlers() {
				a.lives.add(h)
			}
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
