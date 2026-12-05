package router

import (
	"context"
	"net/http"
)

// FastExchange is one request and its response on a server that does not
// build an *http.Request up front, such as httpengine. Request and
// ResponseWriter build the net/http view on first call; it shares the
// status, headers, and body already set. An exchange that also has a
// Context() context.Context method gives a route with no FastScope its
// request context.
type FastExchange interface {
	Method() string
	Path() string
	RawQuery() string
	SetStatus(code int)
	SetContentType(ct string)
	SetHeader(key, value string)
	Write(b []byte) (int, error)
	Request() *http.Request
	ResponseWriter() http.ResponseWriter
}

// FastHostExchange is a FastExchange that knows its request host, the Host
// header or HTTP/2 :authority as sent. ServeFast needs it on a router with
// Host groups; an exchange without it is left to ServeHTTP.
type FastHostExchange interface {
	Host() string
}

// FastScope does, on ServeFast, what the middleware added with
// UseFastBypass does on ServeHTTP.
type FastScope interface {
	// Enter runs before the route and returns its request context.
	Enter(x FastExchange) context.Context
	// Exit runs after the route with the value recover() returned, nil
	// unless the route panicked.
	Exit(ctx context.Context, x FastExchange, recovered any)
	// ResponseWriter wraps the net/http writer a route asks for, as the
	// bypassed middleware wrap theirs.
	ResponseWriter(ctx context.Context, w http.ResponseWriter) http.ResponseWriter
}

// LazyFastScope is a FastScope that builds its request context only when
// the route asks for one, so a route that never does costs no context.
// ServeFast calls EnterLazy before the route instead of Enter, Context the
// first time the route needs the request context (Ctx.Context, Request,
// or ResponseWriter, and Authorize unless the input's is router.Public's),
// and Exit with the context Context returned, or nil if it was never
// called.
type LazyFastScope interface {
	FastScope
	// EnterLazy runs before the route, doing what Enter does to x.
	EnterLazy(x FastExchange)
	// Context returns the request context Enter would have, for the
	// request EnterLazy saw.
	Context(x FastExchange) context.Context
}

// UseFastBypass is Use for middleware that a ServeFast caller applies
// itself, through its FastScope. ServeHTTP runs them as Use does.
func (rt *Router) UseFastBypass(mw ...func(http.Handler) http.Handler) {
	rt.st.mustNotBeFrozen()
	rt.sc.mws = append(rt.sc.mws, mw...)
	for range mw {
		rt.sc.bypass = append(rt.sc.bypass, true)
	}
}

func onlyBypassed(sc *scope) bool {
	for s := sc; s != nil; s = s.parent {
		for _, b := range s.bypass {
			if !b {
				return false
			}
		}
	}
	return true
}

// ServeFast serves x when its route can run without net/http types: a
// typed route (GetJSON, GetText, GetHTML, and the rest) whose middleware
// were all added with UseFastBypass, on a router without an Observer.
// scope stands in for those middleware; nil means none. On a router with
// Host groups, x must also be a FastHostExchange; it is matched by host as
// ServeHTTP matches it, and an invalid host is left to ServeHTTP's 400. For
// any other request it returns false having done nothing, and the caller
// serves the request with ServeHTTP.
func (rt *Router) ServeFast(x FastExchange, scope FastScope) (served bool) {
	s := rt.st
	c, r := s.matchFast(x)
	if r == nil {
		return false
	}
	c.fx, c.st, c.pattern = x, s, r.info.Pattern
	defer s.release(c)
	if scope == nil {
		r.typed(c)
		return true
	}
	if lazy, ok := scope.(LazyFastScope); ok {
		lazy.EnterLazy(x)
		c.fscope, c.flazy = scope, lazy
		served = true
		defer func() { scope.Exit(c.fctx, x, recover()) }()
		r.typed(c)
		return true
	}
	ctx := scope.Enter(x)
	c.fctx, c.fscope = ctx, scope
	served = true
	defer func() { scope.Exit(ctx, x, recover()) }()
	r.typed(c)
	return true
}

// InlineFast reports whether ServeFast would serve x with a route
// registered through Inline. It reads the request line and host only.
func (rt *Router) InlineFast(x FastExchange) bool {
	c, r := rt.st.matchFast(x)
	if r == nil {
		return false
	}
	rt.st.release(c)
	return r.inline
}

// matchFast finds the route ServeFast serves x with and the Ctx holding
// its parameters, which the caller releases; nil and nil when ServeFast
// does not serve x.
func (s *state) matchFast(x FastExchange) (*Ctx, *route) {
	s.freeze()
	if s.observer != nil || s.forwarded != nil {
		return nil, nil
	}
	var c *Ctx
	var r *route
	if s.hosts != nil {
		hx, ok := x.(FastHostExchange)
		if !ok {
			return nil, nil
		}
		c = s.acquire(nil, nil)
		g, ok := s.matchHost(c, hx.Host())
		if ok {
			r, _ = s.findHosted(g, x.Method(), x.Path(), c)
		}
	} else {
		root := s.trees[x.Method()]
		if root == nil {
			return nil, nil
		}
		c = s.acquire(nil, nil)
		r = root.find(x.Path(), c)
	}
	if r == nil || !r.fast {
		s.release(c)
		return nil, nil
	}
	return c, r
}
