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
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// RouteInfo is the compact description of a route that Routes returns.
// InputType and OutputType are empty for plain net/http handlers.
type RouteInfo struct {
	Method     string `json:"method"`
	Pattern    string `json:"pattern"`
	Name       string `json:"name,omitempty"`
	InputType  string `json:"input_type,omitempty"`
	OutputType string `json:"output_type,omitempty"`
}

// Route is the full description of a route that RouteTable returns.
// Kind is "json", "text", or "html" for typed routes, "mount" for mounts,
// "http" for Handle unless WithKind set another (such as "live").
// Middleware lists the functions wrapping the route, outermost first. Host
// is the pattern of the route's Host group, "" for a host-agnostic route.
type Route struct {
	Name       string         `json:"name,omitempty"`
	Method     string         `json:"method"`
	Host       string         `json:"host,omitempty"`
	Path       string         `json:"path"`
	Kind       string         `json:"kind"`
	Handler    string         `json:"handler,omitempty"`
	Input      string         `json:"input,omitempty"`
	Output     string         `json:"output,omitempty"`
	Authorize  *AuthorizeInfo `json:"authorize,omitempty"`
	Middleware []string       `json:"middleware"`
	// Inline reports a typed route registered through Inline.
	Inline bool `json:"inline,omitempty"`
}

// AuthorizeInfo names the Authorize method a typed route runs.
type AuthorizeInfo struct {
	Method string `json:"method"`
	Public bool   `json:"public,omitempty"`
}

// RouteOption customizes one Handle registration.
type RouteOption func(*routeConfig)

type routeConfig struct {
	name string
	kind string
}

// WithName names the route so URL can build its path.
func WithName(name string) RouteOption {
	return func(c *routeConfig) { c.name = name }
}

// WithKind sets the kind RouteTable reports for a Handle route, such as
// "live" for a Live page. Default "http".
func WithKind(kind string) RouteOption {
	return func(c *routeConfig) { c.kind = kind }
}

type ctxKey struct{}

type scope struct {
	parent *scope
	mws    []func(http.Handler) http.Handler
	// bypass[i] reports that mws[i] was added with UseFastBypass.
	bypass []bool
}

type route struct {
	info      RouteInfo
	sc        *scope
	typed     func(*Ctx)
	std       http.Handler
	chain     http.Handler
	kind      string
	handler   string
	authorize *AuthorizeInfo
	params    []paramSpec
	host      *hostGroup
	fast      bool
	inline    bool
}

type mount struct {
	prefix string
	sc     *scope
	h      http.Handler
	final  http.Handler
	host   *hostGroup
}

type state struct {
	frozen atomic.Bool
	once   sync.Once
	trees  map[string]*node
	routes []*route
	mounts []*mount
	names  map[string]*route
	pool   sync.Pool

	observer      Observer
	forwarded     func(*http.Request) (*http.Request, bool)
	forwardedInfo ForwardedInfo
	errReporter   func(context.Context, error)
	renderHook    func(ctx context.Context, page string, d time.Duration, err error)
	errMappers    []func(error) int
	errorPage     func(*http.Request, int, error) Renderer

	hosts        *hostTable
	hostMounts   []*mount
	hostStrict   bool
	urlScheme    string
	notFoundHost http.Handler
}

// Router implements http.Handler. A Router returned by Group shares the route
// table of its parent.
type Router struct {
	st     *state
	sc     *scope
	prefix string
	host   *hostGroup
	inline bool
}

// New returns an empty Router.
func New(opts ...Option) *Router {
	st := &state{
		trees: map[string]*node{},
		names: map[string]*route{},
	}
	for _, o := range opts {
		o(st)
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
	for range mw {
		rt.sc.bypass = append(rt.sc.bypass, false)
	}
}

// Group returns a router for routes under prefix that share this router's
// table. mw wraps every route and mount of the group, inside the parent's
// middleware.
func (rt *Router) Group(prefix string, mw ...func(http.Handler) http.Handler) *Router {
	rt.st.mustNotBeFrozen()
	return &Router{
		st:     rt.st,
		sc:     &scope{parent: rt.sc, mws: mw, bypass: make([]bool, len(mw))},
		prefix: rt.prefix + cleanPrefix(prefix),
		host:   rt.host,
		inline: rt.inline,
	}
}

// Inline returns a router, sharing this one's table, prefix, host, and
// middleware, whose typed routes are marked as never blocking: no I/O,
// locks, or waits. A server with event loops, such as httpengine, may then
// serve them on the loop itself, which is faster for small handlers and
// stalls the loop's other connections while one runs. Use it for routes
// that compute their answer from memory; routes that touch a database or
// the network stay on the plain router. Groups and Host routers made from
// it are inline too.
func (rt *Router) Inline() *Router {
	r := *rt
	r.inline = true
	return &r
}

// Handle registers a net/http handler. Path parameters are also set on the
// request, so h can read them with r.PathValue. It panics on an invalid or
// duplicate route.
func (rt *Router) Handle(method, pattern string, h http.Handler, opts ...RouteOption) {
	rt.add(&route{std: h, info: RouteInfo{Method: method}, kind: "http", handler: handlerName(h)}, pattern, opts)
}

// Mount serves every request under prefix with h, unless a registered route
// matches first. The path is passed to h unchanged: wrap h in
// http.StripPrefix to remove the prefix.
func (rt *Router) Mount(prefix string, h http.Handler) {
	rt.st.mustNotBeFrozen()
	full := rt.prefix + cleanPrefix(prefix)
	m := &mount{prefix: full, sc: rt.sc, h: h, host: rt.host}
	if rt.host != nil {
		rt.host.mounts = append(rt.host.mounts, m)
		rt.st.hostMounts = append(rt.st.hostMounts, m)
		return
	}
	rt.st.mounts = append(rt.st.mounts, m)
}

// Routes lists registered routes in registration order. Mounts appear with
// method "ANY", host-agnostic mounts before Host group mounts. RouteTable
// also reports each route's host.
func (rt *Router) Routes() []RouteInfo {
	out := make([]RouteInfo, 0, len(rt.st.routes)+len(rt.st.mounts)+len(rt.st.hostMounts))
	for _, r := range rt.st.routes {
		out = append(out, r.info)
	}
	for _, m := range rt.st.mounts {
		out = append(out, RouteInfo{Method: "ANY", Pattern: m.prefix + "/"})
	}
	for _, m := range rt.st.hostMounts {
		out = append(out, RouteInfo{Method: "ANY", Pattern: m.prefix + "/"})
	}
	return out
}

// RouteTable lists every route and mount with its full metadata, in
// registration order, mounts last (host-agnostic, then Host group mounts).
func (rt *Router) RouteTable() []Route {
	out := make([]Route, 0, len(rt.st.routes)+len(rt.st.mounts)+len(rt.st.hostMounts))
	for _, r := range rt.st.routes {
		out = append(out, Route{
			Name:       r.info.Name,
			Method:     r.info.Method,
			Host:       hostPattern(r.host),
			Path:       r.info.Pattern,
			Kind:       r.kind,
			Handler:    r.handler,
			Input:      r.info.InputType,
			Output:     r.info.OutputType,
			Authorize:  r.authorize,
			Middleware: middlewareNames(r.sc),
			Inline:     r.inline,
		})
	}
	for _, m := range rt.st.mounts {
		out = append(out, Route{Method: "ANY", Path: m.prefix + "/", Kind: "mount", Handler: handlerName(m.h), Middleware: middlewareNames(m.sc)})
	}
	for _, m := range rt.st.hostMounts {
		out = append(out, Route{Method: "ANY", Host: m.host.pattern, Path: m.prefix + "/", Kind: "mount", Handler: handlerName(m.h), Middleware: middlewareNames(m.sc)})
	}
	return out
}

func middlewareNames(sc *scope) []string {
	var chain []*scope
	for s := sc; s != nil; s = s.parent {
		chain = append(chain, s)
	}
	names := []string{}
	for i := len(chain) - 1; i >= 0; i-- {
		for _, mw := range chain[i].mws {
			names = append(names, shortName(funcName(mw)))
		}
	}
	return names
}

// shortName drops the import path: "example.com/app/policy.Session" is
// "policy.Session".
func shortName(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		return name[i+1:]
	}
	return name
}

func handlerName(h http.Handler) string {
	if f, ok := h.(http.HandlerFunc); ok {
		return funcName(f)
	}
	t := reflect.TypeOf(h)
	if t == nil {
		return ""
	}
	return t.String()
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
	specs, err := parsePattern(full)
	if err != nil {
		panic("router: " + err.Error())
	}
	r.params = specs
	if r.info.Method == "" {
		panic("router: empty method for " + full)
	}
	trees := s.trees
	if g := rt.host; g != nil {
		for _, spec := range specs {
			if g.hasParam(spec.name) {
				panic(fmt.Sprintf("router: route %s %s: path parameter {%s} is also a parameter of host %q", r.info.Method, full, spec.name, g.pattern))
			}
		}
		if g.nparams+len(specs) > maxParams {
			panic(fmt.Sprintf("router: route %s %s on host %q: more than %d parameters", r.info.Method, full, g.pattern, maxParams))
		}
		r.host, trees = g, g.trees
	}
	r.sc = rt.sc
	r.inline = rt.inline && r.typed != nil
	r.info.Pattern = full
	r.info.Name = cfg.name
	if cfg.kind != "" {
		r.kind = cfg.kind
	}
	if cfg.name != "" {
		if _, dup := s.names[cfg.name]; dup {
			panic(fmt.Sprintf("router: duplicate route name %q", cfg.name))
		}
	}
	root := trees[r.info.Method]
	if root == nil {
		root = &node{}
		trees[r.info.Method] = root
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
			r.fast = r.typed != nil && onlyBypassed(r.sc)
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
			r.chain = wrap(probeGate(inner), r.sc)
		}
		for _, m := range s.mounts {
			m.final = wrap(probeGate(m.h), m.sc)
		}
		sortMounts(s.mounts)
		if s.hosts != nil {
			s.hosts.freeze()
		}
	})
}

func sortMounts(mounts []*mount) {
	sort.SliceStable(mounts, func(i, j int) bool {
		return len(mounts[i].prefix) > len(mounts[j].prefix)
	})
}

func findMount(mounts []*mount, path string) *mount {
	for _, m := range mounts {
		if m.matches(path) {
			return m
		}
	}
	return nil
}

func (m *mount) matches(path string) bool {
	return path == m.prefix || strings.HasPrefix(path, m.prefix+"/")
}

func (r *route) serve(c *Ctx) {
	if r.chain == nil {
		if isProbe(c.r) {
			answerProbe(c.w)
			return
		}
		if r.typed != nil {
			r.typed(c)
			return
		}
		c.setPathValues()
		r.std.ServeHTTP(c.w, c.r)
		return
	}
	c.setPathValues()
	req := c.r.WithContext(context.WithValue(c.r.Context(), ctxKey{}, c))
	r.chain.ServeHTTP(c.w, req)
}

// ServeHTTP matches the request and runs its route, a mount, a 405 with an
// Allow header, or a 404.
func (rt *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	s := rt.st
	s.freeze()
	if s.forwarded != nil {
		var ok bool
		req, ok = s.forwarded(req)
		if !ok {
			http.Error(w, "invalid X-Forwarded-Host", http.StatusBadRequest)
			return
		}
	}
	c := s.acquire(w, req)
	c.st = s
	defer s.release(c)

	path := req.URL.Path
	var r *route
	var m *mount
	var g *hostGroup
	if s.hosts != nil {
		var ok bool
		if r, m, g, ok = s.routeHTTPHost(w, req, c); !ok {
			return
		}
	} else {
		if root := s.trees[req.Method]; root != nil {
			r = root.find(path, c)
		}
		if r == nil {
			m = findMount(s.mounts, path)
		}
	}
	pattern := ""
	switch {
	case r != nil:
		pattern = r.info.Pattern
	case m != nil:
		pattern = m.prefix + "/"
	}
	c.pattern = pattern
	if h, ok := req.Context().Value(patternKey{}).(*patternHolder); ok {
		h.pattern = pattern
	}
	if s.observer != nil {
		defer s.observe(c, pattern)()
		w, req = c.w, c.r
	}
	if r != nil {
		r.serve(c)
		return
	}
	if m != nil {
		if c.nparams > 0 {
			c.setPathValues()
		}
		m.final.ServeHTTP(w, req)
		return
	}
	var allow []string
	if s.hosts != nil {
		allow = s.hostAllow(g, req.Method, path, c)
	} else {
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
	}
	if len(allow) > 0 {
		sort.Strings(allow)
		w.Header().Set("Allow", strings.Join(allow, ", "))
		http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
		return
	}
	if s.hosts != nil && g == nil && s.notFoundHost != nil {
		s.notFoundHost.ServeHTTP(w, req)
		return
	}
	http.NotFound(w, req)
}
