package router

import (
	"context"
	"net/http"
	"sync/atomic"
)

// ExportInfo marks a request made by a static exporter rather than a
// browser. It lives only in the request context, so the network cannot set
// it.
type ExportInfo struct {
	// SiteOrigin is the origin the static site is served from, such as
	// "https://example.com".
	SiteOrigin string
	// LiveBase is the URL prefix a Live shell joins at: an absolute
	// "https://app.example.com/_fletch/live" or a relative "/_fletch/live".
	LiveBase string
	// Credentials reports that the site's Live and backend calls carry the
	// user's cookies.
	Credentials bool
	// ShellEmpty asks a Live page for an empty shell: no Mount at export.
	ShellEmpty bool
	// Probe runs every middleware of the matched route or mount and then,
	// instead of its handler, answers 204 with ProbeHeader set to "reached".
	Probe bool
}

// ProbeHeader is set to "reached" on a probe that passed every middleware.
const ProbeHeader = "X-Fletch-Probe"

type exportKey struct{}

// probing is set once any probe context exists, so routes skip the context
// lookup in processes that never probe.
var probing atomic.Bool

// WithExport returns ctx carrying info.
func WithExport(ctx context.Context, info ExportInfo) context.Context {
	if info.Probe {
		probing.Store(true)
	}
	return context.WithValue(ctx, exportKey{}, info)
}

// ExportFrom returns the ExportInfo of ctx, if any.
func ExportFrom(ctx context.Context) (ExportInfo, bool) {
	info, ok := ctx.Value(exportKey{}).(ExportInfo)
	return info, ok
}

func isProbe(r *http.Request) bool {
	if !probing.Load() {
		return false
	}
	info, ok := ExportFrom(r.Context())
	return ok && info.Probe
}

func answerProbe(w http.ResponseWriter) {
	w.Header().Set(ProbeHeader, "reached")
	w.WriteHeader(http.StatusNoContent)
}

// probeGate stands in front of a final handler, after all middleware.
func probeGate(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isProbe(r) {
			answerProbe(w)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Alias registers alias as another path of the route at method and
// pattern: the same handler behind the same middleware, so a group's
// middleware guards both paths. The alias is registered at the root of the
// table, outside any group prefix. It panics when no host-agnostic route
// matches method and pattern.
func (rt *Router) Alias(method, pattern, alias string, opts ...RouteOption) {
	src := rt.st.find(method, pattern)
	if src == nil {
		panic("router: Alias: no route " + method + " " + pattern)
	}
	r := &route{std: src.std, typed: src.typed, info: RouteInfo{Method: method, InputType: src.info.InputType, OutputType: src.info.OutputType}, kind: src.kind, handler: src.handler, authorize: src.authorize}
	root := &Router{st: rt.st, sc: src.sc}
	root.add(r, alias, opts)
}

// RouteHandler returns the handler registered with Handle for the
// host-agnostic route at method and pattern, without its middleware.
func (rt *Router) RouteHandler(method, pattern string) (http.Handler, bool) {
	r := rt.st.find(method, pattern)
	if r == nil || r.std == nil {
		return nil, false
	}
	return r.std, true
}

func (s *state) find(method, pattern string) *route {
	for _, r := range s.routes {
		if r.host == nil && r.info.Method == method && r.info.Pattern == pattern {
			return r
		}
	}
	return nil
}
