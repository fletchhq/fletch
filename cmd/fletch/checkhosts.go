package main

import (
	"fmt"
	goast "go/ast"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/router"
)

// The W08xx diagnostics of fletch check, about Host groups and on-demand
// TLS.
const (
	codeHostPattern    = "W0800"
	codeHostLeak       = "W0801"
	codeHostAsk        = "W0802"
	codeHostAskGuard   = "W0803"
	codeHostLiveBinder = "W0804"
)

const (
	domainsModule = fletchModule + "/domains"
	askPath       = "/_fletch/tls/ask"
)

// askGuards are the domains.AskOption constructors that restrict who may
// use the ask endpoint. WithAllowHost approves names, not callers, and
// WithInsecureNoGuard opts out, so neither counts.
var askGuards = []string{"WithAskToken", "WithAskPeers"}

// infraPrefixes are the paths every host serves: probes, metrics, assets,
// and Fletch's own endpoints.
var infraPrefixes = []string{"/healthz", "/readyz", "/metrics", "/assets", "/_fletch"}

type foundPos struct {
	file      string
	line, col int
	host      string
}

func isInfraPattern(p string) bool {
	for _, prefix := range infraPrefixes {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}

// noteAsk records a call on a Host group, or a typed helper given one, that
// registers the ask path or an AskHandler.
func (w *routeWalker) noteAsk(call *goast.CallExpr) {
	var g groupVal
	if sel, ok := call.Fun.(*goast.SelectorExpr); ok {
		g = w.eval(sel.X)
	}
	if !g.hosted && len(call.Args) > 0 {
		g = w.eval(call.Args[0])
	}
	if !g.hosted {
		return
	}
	for _, a := range call.Args {
		lit, isLit := stringLit(a)
		if !(isLit && g.prefix+lit == askPath) && !containsCall(a, "AskHandler") {
			continue
		}
		p := foundPos{host: g.host}
		p.file, p.line, p.col = w.t.pos(call.Pos())
		w.asks = append(w.asks, p)
		return
	}
}

// containsCall reports whether e contains a call of a function or method
// named name.
func containsCall(e goast.Expr, name string) bool {
	found := false
	goast.Inspect(e, func(n goast.Node) bool {
		if c, ok := n.(*goast.CallExpr); ok && callName(c.Fun) == name {
			found = true
		}
		return !found
	})
	return found
}

// checkHosts reports W0800–W0804. It is static: it reads Host groups,
// the ask endpoint, domains.AskHandler, and Live handlers from the Go
// source, so it judges what the app registers when its literals say so.
func checkHosts(t *sourceTree) []ax.Diagnostic {
	routes, asks := findRoutesAndAsks(t)
	var out []ax.Diagnostic
	out = append(out, hostPatternDiagnostics(t, routes)...)
	hostGroups := hasHostGroups(t, routes)
	if hostGroups {
		out = append(out, hostLeakDiagnostics(t, routes)...)
	}
	for _, a := range asks {
		at := "a Host group"
		if a.host != "" {
			at = fmt.Sprintf("Host(%q)", a.host)
		}
		out = append(out, diag(codeHostAsk, ax.SeverityError, a.file, a.line, a.col,
			fmt.Sprintf("the on-demand TLS ask endpoint %s is registered inside %s, but Caddy calls it on a loopback host that no group matches", askPath, at),
			"register it on the root router, outside every Host(...) group, so it answers on any host"))
	}
	out = append(out, askGuardDiagnostics(t)...)
	if hostGroups {
		out = append(out, liveBindingDiagnostics(t)...)
	}
	return out
}

// hostCalls lists the Host("literal") calls of the source.
func hostCalls(t *sourceTree) []foundPos {
	var out []foundPos
	for i, f := range t.files {
		goast.Inspect(f, func(n goast.Node) bool {
			call, ok := n.(*goast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*goast.SelectorExpr)
			if !ok || sel.Sel.Name != "Host" {
				return true
			}
			if lit, ok := stringLit(call.Args[0]); ok {
				p := foundPos{host: lit}
				_, p.line, p.col = t.pos(call.Pos())
				p.file = t.paths[i]
				out = append(out, p)
			}
			return true
		})
	}
	return out
}

func hasHostGroups(t *sourceTree, routes []foundRoute) bool {
	for _, r := range routes {
		if r.hosted {
			return true
		}
	}
	return len(hostCalls(t)) > 0
}

// recovered runs fn and returns its panic as an error, so the check uses
// exactly the router's rules.
func recovered(fn func()) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%v", r)
		}
	}()
	fn()
	return nil
}

// hostPatternDiagnostics reports W0800: a Host pattern the router rejects,
// two parameter patterns of one shape, and a route whose path parameter
// shares a name with a parameter of its host. Each panics at boot.
func hostPatternDiagnostics(t *sourceTree, routes []foundRoute) []ax.Diagnostic {
	var out []ax.Diagnostic
	hint := "use a valid host or {label} pattern, and give host and path parameters different names"
	all := router.New()
	valid := map[string]bool{}
	for _, c := range hostCalls(t) {
		if err := recovered(func() { router.New().Host(c.host) }); err != nil {
			out = append(out, diag(codeHostPattern, ax.SeverityError, c.file, c.line, c.col, strings.TrimPrefix(err.Error(), "router: "), hint))
			continue
		}
		if err := recovered(func() { all.Host(c.host) }); err != nil {
			out = append(out, diag(codeHostPattern, ax.SeverityError, c.file, c.line, c.col, strings.TrimPrefix(err.Error(), "router: "),
				"two parameter patterns of the same shape match the same hosts; keep one, or make them differ in a static label or a regexp"))
			continue
		}
		valid[c.host] = true
	}
	for _, r := range routes {
		if !r.hosted || r.host == "" || !valid[r.host] || r.opaque {
			continue
		}
		if err := registerRoute(router.New(), r.method, r.pattern, ""); err != nil {
			continue
		}
		err := recovered(func() {
			router.New().Host(r.host).Handle(r.method, r.pattern, http.NotFoundHandler())
		})
		if err != nil {
			out = append(out, diag(codeHostPattern, ax.SeverityError, r.file, r.line, r.col, strings.TrimPrefix(err.Error(), "router: "), hint))
		}
	}
	return out
}

// hostLeakDiagnostics reports W0801 for each root route that is not
// infrastructure while fallthrough is on, since it answers on every host.
func hostLeakDiagnostics(t *sourceTree, routes []foundRoute) []ax.Diagnostic {
	if fallthroughOffOrUnknown(t) {
		return nil
	}
	var out []ax.Diagnostic
	for _, r := range routes {
		if r.hosted || r.opaque || isInfraPattern(r.pattern) {
			continue
		}
		out = append(out, diag(codeHostLeak, ax.SeverityWarning, r.file, r.line, r.col,
			fmt.Sprintf("%s %s is registered outside every Host group, and host fallthrough is on, so it also answers on every host the app serves", r.method, r.pattern),
			"move it into a Host(...) group, or pass router.WithHostFallthrough(false) so each group serves only its own routes"))
	}
	return out
}

// fallthroughOffOrUnknown reports whether the source calls
// WithHostFallthrough with anything but the literal true.
func fallthroughOffOrUnknown(t *sourceTree) bool {
	off := false
	for _, f := range t.files {
		goast.Inspect(f, func(n goast.Node) bool {
			call, ok := n.(*goast.CallExpr)
			if !ok || callName(call.Fun) != "WithHostFallthrough" || len(call.Args) != 1 {
				return true
			}
			if id, ok := call.Args[0].(*goast.Ident); !ok || id.Name != "true" {
				off = true
			}
			return true
		})
	}
	return off
}

// askGuardDiagnostics reports W0803 for domains.AskHandler calls whose
// options include no guard. A call that passes an option slice or a
// variable is not judged.
func askGuardDiagnostics(t *sourceTree) []ax.Diagnostic {
	var out []ax.Diagnostic
	for i, f := range t.files {
		name := importName(f, domainsModule, "domains")
		if name == "" || name == "_" || name == "." {
			continue
		}
		goast.Inspect(f, func(n goast.Node) bool {
			call, ok := n.(*goast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*goast.SelectorExpr)
			if !ok || sel.Sel.Name != "AskHandler" {
				return true
			}
			if id, ok := sel.X.(*goast.Ident); !ok || id.Name != name {
				return true
			}
			if askGuarded(call) {
				return true
			}
			_, line, col := t.pos(call.Pos())
			out = append(out, diag(codeHostAskGuard, ax.SeverityError, filepath.ToSlash(t.paths[i]), line, col,
				"domains.AskHandler has no guard option, so anyone who can reach it can make Caddy request certificates for any name",
				"pass domains.WithAskToken(...) or domains.WithAskPeers(...); without either the handler answers 403 unless WithInsecureNoGuard is set"))
			return true
		})
	}
	return out
}

func askGuarded(call *goast.CallExpr) bool {
	if call.Ellipsis.IsValid() {
		return true
	}
	for _, a := range call.Args[min(1, len(call.Args)):] {
		c, ok := a.(*goast.CallExpr)
		if !ok {
			return true
		}
		if slices.Contains(askGuards, callName(c.Fun)) {
			return true
		}
	}
	return false
}

// liveBindingDiagnostics reports W0804 for Live handlers created without
// live.WithHostBinding in an app that has Host groups.
func liveBindingDiagnostics(t *sourceTree) []ax.Diagnostic {
	var out []ax.Diagnostic
	for i, f := range t.files {
		root := importName(f, fletchModule, "fletch")
		liveName := importName(f, fletchModule+"/live", "live")
		goast.Inspect(f, func(n goast.Node) bool {
			call, ok := n.(*goast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*goast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := sel.X.(*goast.Ident)
			if !ok {
				return true
			}
			first := -1
			switch {
			case id.Name == root && root != "" && root != "_" && sel.Sel.Name == "MountLive":
				first = 4
			case id.Name == root && root != "" && root != "_" && sel.Sel.Name == "Live":
				first = 1
			case id.Name == liveName && liveName != "" && liveName != "_" && sel.Sel.Name == "New":
				first = 1
			}
			if first < 0 || call.Ellipsis.IsValid() || hostBound(call.Args[min(first, len(call.Args)):]) {
				return true
			}
			_, line, col := t.pos(call.Pos())
			out = append(out, diag(codeHostLiveBinder, ax.SeverityWarning, filepath.ToSlash(t.paths[i]), line, col,
				"this Live handler is not bound to the request host, so a session started on one tenant domain can be joined from another",
				"pass live.WithHostBinding() to the handler"))
			return true
		})
	}
	return out
}

// hostBound reports whether opts include live.WithHostBinding, or contain
// anything that might.
func hostBound(opts []goast.Expr) bool {
	for _, o := range opts {
		c, ok := o.(*goast.CallExpr)
		if !ok || callName(c.Fun) == "WithHostBinding" {
			return true
		}
	}
	return false
}
