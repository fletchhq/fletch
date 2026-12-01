// Package router is a standalone HTTP router: a per-method radix tree with
// static-segment priority, {param} capture into a pooled Ctx, typed JSON
// routes, named routes with URL building, and plain net/http interop.
//
// Register every route before the first request is served.
package router

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
)

// RouteInfo describes one registered route for introspection. InputType and
// OutputType are empty for plain net/http handlers.
type RouteInfo struct {
	Method     string `json:"method"`
	Pattern    string `json:"pattern"`
	Name       string `json:"name,omitempty"`
	InputType  string `json:"input_type,omitempty"`
	OutputType string `json:"output_type,omitempty"`
}

// RouteOption customizes one route registration.
type RouteOption func(*routeConfig)

type routeConfig struct {
	name string
}

// WithName names the route so URL can build its path.
func WithName(name string) RouteOption {
	return func(c *routeConfig) { c.name = name }
}

type ctxKey struct{}

type scope struct {
	parent *scope
	mws    []func(http.Handler) http.Handler
}

type route struct {
	info  RouteInfo
	sc    *scope
	typed func(*Ctx)
	std   http.Handler
	chain http.Handler
}

type mount struct {
	prefix string
	sc     *scope
	h      http.Handler
	final  http.Handler
}

type state struct {
	frozen atomic.Bool
	once   sync.Once
	trees  map[string]*node
	routes []*route
	mounts []*mount
	names  map[string]*route
	pool   sync.Pool
}

// Router implements http.Handler. A Router returned by Group shares the route
// table of its parent.
type Router struct {
	st     *state
	sc     *scope
	prefix string
}

// New returns an empty Router.
func New() *Router {
	st := &state{
		trees: map[string]*node{},
		names: map[string]*route{},
	}
	st.pool.New = func() any { return new(Ctx) }
	return &Router{st: st, sc: &scope{}}
}

// Use adds middleware to this router or group. It applies to every route and
// mount in the same scope and below, including ones registered earlier. The
// first middleware is the outermost.
func (rt *Router) Use(mw ...func(http.Handler) http.Handler) {
	rt.st.mustNotBeFrozen()
	rt.sc.mws = append(rt.sc.mws, mw...)
}

// Group registers routes under prefix with their own middleware scope.
func (rt *Router) Group(prefix string, fn func(*Router)) {
	fn(&Router{
		st:     rt.st,
		sc:     &scope{parent: rt.sc},
		prefix: rt.prefix + cleanPrefix(prefix),
	})
}

// Handle registers a net/http handler. Path parameters are also set on the
// request, so h can read them with r.PathValue. It panics on an invalid or
// duplicate route.
func (rt *Router) Handle(method, pattern string, h http.Handler, opts ...RouteOption) {
	rt.add(&route{std: h, info: RouteInfo{Method: method}}, pattern, opts)
}

// Mount serves every request under prefix with h, unless a registered route
// matches first. The path is passed to h unchanged: wrap h in
// http.StripPrefix to remove the prefix.
func (rt *Router) Mount(prefix string, h http.Handler) {
	rt.st.mustNotBeFrozen()
	full := rt.prefix + cleanPrefix(prefix)
	rt.st.mounts = append(rt.st.mounts, &mount{prefix: full, sc: rt.sc, h: h})
}

// Routes lists registered routes in registration order. Mounts appear with
// method "ANY".
func (rt *Router) Routes() []RouteInfo {
	out := make([]RouteInfo, 0, len(rt.st.routes)+len(rt.st.mounts))
	for _, r := range rt.st.routes {
		out = append(out, r.info)
	}
	for _, m := range rt.st.mounts {
		out = append(out, RouteInfo{Method: "ANY", Pattern: m.prefix + "/"})
	}
	return out
}

func cleanPrefix(prefix string) string {
	prefix = strings.TrimSuffix(prefix, "/")
	if prefix != "" && prefix[0] != '/' {
		panic(fmt.Sprintf("router: prefix %q must start with /", prefix))
	}
	return prefix
}

func (s *state) mustNotBeFrozen() {
	if s.frozen.Load() {
		panic("router: registration after the first request")
	}
}

func (rt *Router) add(r *route, pattern string, opts []RouteOption) {
	s := rt.st
	s.mustNotBeFrozen()
	var cfg routeConfig
	for _, o := range opts {
		o(&cfg)
	}
	full := rt.prefix + pattern
	if _, err := parsePattern(full); err != nil {
		panic("router: " + err.Error())
	}
	if r.info.Method == "" {
		panic("router: empty method for " + full)
	}
	r.sc = rt.sc
	r.info.Pattern = full
	r.info.Name = cfg.name
	if cfg.name != "" {
		if _, dup := s.names[cfg.name]; dup {
			panic(fmt.Sprintf("router: duplicate route name %q", cfg.name))
		}
	}
	root := s.trees[r.info.Method]
	if root == nil {
		root = &node{}
		s.trees[r.info.Method] = root
	}
	if err := root.insert(full, r); err != nil {
		panic("router: " + err.Error())
	}
	if cfg.name != "" {
		s.names[cfg.name] = r
	}
	s.routes = append(s.routes, r)
}

func wrap(h http.Handler, sc *scope) http.Handler {
	var chain [][]func(http.Handler) http.Handler
	for s := sc; s != nil; s = s.parent {
		chain = append(chain, s.mws)
	}
	for i := 0; i < len(chain); i++ {
		mws := chain[i]
		for j := len(mws) - 1; j >= 0; j-- {
			h = mws[j](h)
		}
	}
	return h
}

func hasMiddleware(sc *scope) bool {
	for s := sc; s != nil; s = s.parent {
		if len(s.mws) > 0 {
			return true
		}
	}
	return false
}

func (s *state) freeze() {
	s.once.Do(func() {
		s.frozen.Store(true)
		for _, r := range s.routes {
			if !hasMiddleware(r.sc) {
				continue
			}
			inner := r.std
			if r.typed != nil {
				typed := r.typed
				inner = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					c := req.Context().Value(ctxKey{}).(*Ctx)
					c.check()
					c.w, c.r = w, req
					typed(c)
				})
			}
			r.chain = wrap(inner, r.sc)
		}
		for _, m := range s.mounts {
			m.final = wrap(m.h, m.sc)
		}
		sort.SliceStable(s.mounts, func(i, j int) bool {
			return len(s.mounts[i].prefix) > len(s.mounts[j].prefix)
		})
	})
}

func (m *mount) matches(path string) bool {
	return path == m.prefix || strings.HasPrefix(path, m.prefix+"/")
}

func (r *route) serve(c *Ctx) {
	if r.chain == nil {
		if r.typed != nil {
			r.typed(c)
			return
		}
		c.setPathValues()
		r.std.ServeHTTP(c.w, c.r)
		return
	}
	if r.std != nil {
		c.setPathValues()
	}
	req := c.r.WithContext(context.WithValue(c.r.Context(), ctxKey{}, c))
	r.chain.ServeHTTP(c.w, req)
}

// ServeHTTP matches the request and runs its route, a mount, a 405 with an
// Allow header, or a 404.
func (rt *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s := rt.st
	s.freeze()
	c := s.acquire(w, req)
	defer s.release(c)

	path := req.URL.Path
	if root := s.trees[req.Method]; root != nil {
		if r := root.find(path, c); r != nil {
			r.serve(c)
			return
		}
	}
	for _, m := range s.mounts {
		if m.matches(path) {
			m.final.ServeHTTP(w, req)
			return
		}
	}
	var allow []string
	for method, root := range s.trees {
		if method == req.Method {
			continue
		}
		if root.find(path, c) != nil {
			allow = append(allow, method)
		}
		for i := 0; i < c.nparams; i++ {
			c.params[i] = param{}
		}
		c.nparams = 0
	}
	if len(allow) > 0 {
		sort.Strings(allow)
		w.Header().Set("Allow", strings.Join(allow, ", "))
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	http.NotFound(w, req)
}
