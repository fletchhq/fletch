package router

import (
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"sort"
	"strings"
)

// hostTable holds the host groups of a router that registered at least one
// with Host. A router that never did keeps state.hosts nil and routes
// without looking at the request host.
type hostTable struct {
	exact  map[string]*hostGroup
	params []*hostGroup
	any    *hostGroup
}

// hostGroup is the route table of one host pattern.
type hostGroup struct {
	pattern string
	labels  []hostLabel
	nparams int
	nstatic int
	nre     int
	trees   map[string]*node
	mounts  []*mount
}

// hostLabel is one dot-separated label of a parameter pattern: static text,
// or a {name} or {name:regexp} that matches one whole DNS label.
type hostLabel struct {
	static string
	param  bool
	spec   paramSpec
}

// WithHostFallthrough sets whether a request whose host matched a Host group
// but none of its routes or mounts goes on to the host-agnostic routes. The
// default is true, so infrastructure routes such as /healthz and /assets/
// serve on every host. Off, a matched group is strict and answers 404 or
// 405 from its own routes only.
func WithHostFallthrough(on bool) Option {
	return func(s *state) { s.hostStrict = !on }
}

// WithURLScheme sets the scheme AbsURL and AbsURLOn write. Default "https".
func WithURLScheme(scheme string) Option {
	return func(s *state) { s.urlScheme = scheme }
}

// WithNotFoundHost sets the handler for a request whose host matched no Host
// group (and there is no "*" group) when no host-agnostic route or mount
// matched either. Default http.NotFound.
func WithNotFoundHost(h http.Handler) Option {
	return func(s *state) { s.notFoundHost = h }
}

// Host returns a Router whose routes and mounts match only requests whose
// host matches pattern. It shares the route table. mw wraps the group.
//
// pattern is an exact host ("admin.example.com"), one with single-label
// parameters ("{site}.example.com", "{site:[a-z0-9-]{3,40}}.example.com"),
// or "*" for any host no other group matches. A parameter matches exactly one
// DNS label and never an IP address; read it with Param or r.PathValue. An
// exact pattern beats a parameter pattern, which beats "*"; among parameter
// patterns, more static labels win, then more constrained parameters, then
// registration order. Host panics on an invalid pattern, on two parameter
// patterns of the same shape with different names, and when called on a
// Router that Host returned.
func (rt *Router) Host(pattern string, mw ...func(http.Handler) http.Handler) *Router {
	s := rt.st
	s.mustNotBeFrozen()
	if rt.host != nil {
		panic(fmt.Sprintf("router: Host(%q) inside Host(%q)", pattern, rt.host.pattern))
	}
	g, err := s.hostGroup(pattern)
	if err != nil {
		panic("router: " + err.Error())
	}
	return &Router{
		st:     s,
		sc:     &scope{parent: rt.sc, mws: mw, bypass: make([]bool, len(mw))},
		prefix: rt.prefix,
		host:   g,
		inline: rt.inline,
	}
}

// hostGroup returns the group for pattern, adding it on first use.
func (s *state) hostGroup(pattern string) (*hostGroup, error) {
	if s.hosts == nil {
		s.hosts = &hostTable{exact: map[string]*hostGroup{}}
	}
	t := s.hosts
	switch {
	case pattern == "*":
		if t.any == nil {
			t.any = &hostGroup{pattern: "*", trees: map[string]*node{}}
		}
		return t.any, nil
	case strings.ContainsRune(pattern, '{'):
		g, err := parseHostPattern(pattern)
		if err != nil {
			return nil, err
		}
		for _, p := range t.params {
			if p.pattern == g.pattern {
				return p, nil
			}
			if p.sameShape(g) {
				return nil, fmt.Errorf("host pattern %q is ambiguous with %q", pattern, p.pattern)
			}
		}
		t.params = append(t.params, g)
		return g, nil
	}
	host, err := parseExactHost(pattern)
	if err != nil {
		return nil, err
	}
	g := t.exact[host]
	if g == nil {
		g = &hostGroup{pattern: host, trees: map[string]*node{}}
		t.exact[host] = g
	}
	return g, nil
}

func parseExactHost(pattern string) (string, error) {
	if strings.ContainsRune(pattern, '*') {
		return "", fmt.Errorf("host pattern %q: only a bare \"*\" is a wildcard; use a {param} label", pattern)
	}
	host, port, ok := splitHost(pattern)
	if !ok || port != "" || strings.HasSuffix(pattern, ":") {
		return "", fmt.Errorf("host pattern %q is not a valid host", pattern)
	}
	return host, nil
}

func parseHostPattern(pattern string) (*hostGroup, error) {
	g := &hostGroup{trees: map[string]*node{}}
	rest := pattern
	for {
		end := 0
		for end < len(rest) && rest[end] != '.' {
			if rest[end] == '{' {
				c := paramClose(rest, end)
				if c < 0 {
					return nil, fmt.Errorf("host pattern %q: unclosed {", pattern)
				}
				end = c
			}
			end++
		}
		label := rest[:end]
		var l hostLabel
		switch {
		case label == "":
			return nil, fmt.Errorf("host pattern %q: empty label", pattern)
		case label[0] == '{':
			spec, next, err := scanParam(label, 0)
			if err != nil {
				return nil, fmt.Errorf("host %w", err)
			}
			if spec.catchAll || next != len(label) || spec.suffix != "" || strings.ContainsRune(spec.name, '.') {
				return nil, fmt.Errorf("host pattern %q: {%s} must be a whole label", pattern, spec.name)
			}
			for _, o := range g.labels {
				if o.param && o.spec.name == spec.name {
					return nil, fmt.Errorf("host pattern %q: duplicate parameter {%s}", pattern, spec.name)
				}
			}
			l = hostLabel{param: true, spec: spec}
			g.nparams++
			if spec.re != nil {
				g.nre++
			}
		default:
			lower := strings.ToLower(label)
			if strings.ContainsAny(lower, "{}") || !validLabel(lower) {
				return nil, fmt.Errorf("host pattern %q: invalid label %q", pattern, label)
			}
			l = hostLabel{static: lower}
			g.nstatic++
		}
		g.labels = append(g.labels, l)
		if end == len(rest) {
			break
		}
		rest = rest[end+1:]
	}
	if g.nparams > maxParams {
		return nil, fmt.Errorf("host pattern %q: more than %d parameters", pattern, maxParams)
	}
	var b strings.Builder
	for i, l := range g.labels {
		if i > 0 {
			b.WriteByte('.')
		}
		if !l.param {
			b.WriteString(l.static)
			continue
		}
		b.WriteByte('{')
		b.WriteString(l.spec.name)
		if l.spec.expr != "" {
			b.WriteByte(':')
			b.WriteString(l.spec.expr)
		}
		b.WriteByte('}')
	}
	g.pattern = b.String()
	return g, nil
}

// sameShape reports whether g and o match exactly the same hosts.
func (g *hostGroup) sameShape(o *hostGroup) bool {
	if len(g.labels) != len(o.labels) {
		return false
	}
	for i, a := range g.labels {
		b := o.labels[i]
		if a.param != b.param || a.static != b.static || a.param && a.spec.expr != b.spec.expr {
			return false
		}
	}
	return true
}

func sortParamGroups(params []*hostGroup) {
	sort.SliceStable(params, func(i, j int) bool {
		a, b := params[i], params[j]
		if a.nstatic != b.nstatic {
			return a.nstatic > b.nstatic
		}
		return a.nre > b.nre
	})
}

// freeze orders parameter groups: more static labels, then more
// constrained parameters, then registration order. It also orders each
// group's mounts longest prefix first, as the root mounts are.
func (t *hostTable) freeze() {
	sortParamGroups(t.params)
	groups := append([]*hostGroup{t.any}, t.params...)
	for _, g := range t.exact {
		groups = append(groups, g)
	}
	for _, g := range groups {
		if g == nil {
			continue
		}
		for _, m := range g.mounts {
			m.final = wrap(probeGate(m.h), m.sc)
		}
		sortMounts(g.mounts)
	}
}

// match returns the group for a normalized host and writes its parameters
// to c, or returns nil.
func (t *hostTable) match(host string, c *Ctx) *hostGroup {
	if g := t.exact[host]; g != nil {
		return g
	}
	if len(t.params) > 0 && !isIPHost(host) {
		for _, g := range t.params {
			if g.matchLabels(host, c) {
				return g
			}
		}
	}
	return t.any
}

// matchSorted is match for a table that may not be frozen yet: it matches
// against a sorted copy of the parameter groups.
func (t *hostTable) matchSorted(host string, c *Ctx) *hostGroup {
	cp := &hostTable{exact: t.exact, any: t.any, params: slices.Clone(t.params)}
	sortParamGroups(cp.params)
	return cp.match(host, c)
}

func (g *hostGroup) matchLabels(host string, c *Ctx) bool {
	base := c.nparams
	if g.captureLabels(host, c) {
		return true
	}
	for c.nparams > base {
		c.nparams--
		c.params[c.nparams] = param{}
	}
	return false
}

func (g *hostGroup) captureLabels(host string, c *Ctx) bool {
	rest := host
	for i, l := range g.labels {
		label := rest
		j := strings.IndexByte(rest, '.')
		if last := i == len(g.labels)-1; last != (j < 0) {
			return false
		} else if !last {
			label, rest = rest[:j], rest[j+1:]
		}
		if !l.param {
			if label != l.static {
				return false
			}
			continue
		}
		if l.spec.re != nil && !l.spec.re.MatchString(label) {
			return false
		}
		c.params[c.nparams] = param{name: l.spec.name, value: label}
		c.nparams++
	}
	return true
}

func isIPHost(host string) bool {
	if host[0] == '[' {
		return true
	}
	i := strings.LastIndexByte(host, '.')
	return allDigits(host[i+1:])
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// NormalizeHost returns the request host h as routing compares it: port
// removed, one trailing dot removed, ASCII lowercase, and an IPv6 address in
// brackets in its canonical form. ok is false for an empty host, a name over
// 253 bytes, an empty or over-63-byte label, a label that starts or ends
// with '-', any byte outside [a-z0-9-.] after lowercasing (so non-ASCII and
// unconverted IDNs are rejected), and an all-numeric name that is not an
// IPv4 address. It does not allocate when h is already lowercase with no
// port and no trailing dot.
func NormalizeHost(h string) (string, bool) {
	host, _, ok := splitHost(h)
	return host, ok
}

// splitHost normalizes the host part of h and returns its port, if any,
// separately.
func splitHost(h string) (host, port string, ok bool) {
	if h == "" {
		return "", "", false
	}
	if h[0] == '[' {
		end := strings.IndexByte(h, ']')
		if end < 0 {
			return "", "", false
		}
		if rest := h[end+1:]; rest != "" {
			if rest[0] != ':' || !validPort(rest[1:]) {
				return "", "", false
			}
			port = rest[1:]
		}
		host, ok = normalizeIPv6(h[1:end])
		return host, port, ok
	}
	if i := strings.IndexByte(h, ':'); i >= 0 {
		if strings.IndexByte(h[i+1:], ':') >= 0 {
			host, ok = normalizeIPv6(h)
			return host, "", ok
		}
		if !validPort(h[i+1:]) {
			return "", "", false
		}
		h, port = h[:i], h[i+1:]
	}
	if n := len(h); n > 0 && h[n-1] == '.' {
		h = h[:n-1]
	}
	if h == "" || len(h) > 253 {
		return "", "", false
	}
	upper := false
	start := 0
	for i := 0; i <= len(h); i++ {
		if i == len(h) || h[i] == '.' {
			if n := i - start; n == 0 || n > 63 || h[start] == '-' || h[i-1] == '-' {
				return "", "", false
			}
			start = i + 1
			continue
		}
		switch b := h[i]; {
		case 'a' <= b && b <= 'z', '0' <= b && b <= '9', b == '-':
		case 'A' <= b && b <= 'Z':
			upper = true
		default:
			return "", "", false
		}
	}
	if upper {
		h = strings.ToLower(h)
	}
	if last := h[strings.LastIndexByte(h, '.')+1:]; allDigits(last) {
		a, err := netip.ParseAddr(h)
		if err != nil || !a.Is4() {
			return "", "", false
		}
	}
	return h, port, true
}

func normalizeIPv6(s string) (string, bool) {
	a, err := netip.ParseAddr(s)
	if err != nil || !a.Is6() || a.Zone() != "" {
		return "", false
	}
	return "[" + a.String() + "]", true
}

func validPort(p string) bool {
	return p == "" || len(p) <= 5 && allDigits(p)
}

func validLabel(l string) bool {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return false
	}
	for i := 0; i < len(l); i++ {
		b := l[i]
		if !('a' <= b && b <= 'z' || '0' <= b && b <= '9' || b == '-') {
			return false
		}
	}
	return true
}

// matchHost normalizes the request host and finds its group. ok is false
// when the host is present but invalid. An empty host (HTTP/1.0 without a
// Host header) matches no group.
func (s *state) matchHost(c *Ctx, raw string) (g *hostGroup, ok bool) {
	if raw == "" {
		return nil, true
	}
	host, ok := NormalizeHost(raw)
	if !ok {
		return nil, false
	}
	c.host = host
	if g = s.hosts.match(host, c); g != nil {
		c.hostPattern = g.pattern
	}
	return g, true
}

// routeHTTPHost is the ServeHTTP lookup for a router with Host groups. It
// answers 400 and returns ok false for an invalid host.
func (s *state) routeHTTPHost(w http.ResponseWriter, req *http.Request, c *Ctx) (*route, *mount, *hostGroup, bool) {
	g, ok := s.matchHost(c, req.Host)
	if !ok {
		http.Error(w, "invalid Host", http.StatusBadRequest)
		return nil, nil, nil, false
	}
	r, m := s.findHosted(g, req.Method, req.URL.Path, c)
	return r, m, g, true
}

// findHosted matches method and path in g, then, unless g is strict, in the
// host-agnostic table. Host parameters are dropped when it falls through.
func (s *state) findHosted(g *hostGroup, method, path string, c *Ctx) (*route, *mount) {
	if g != nil {
		if root := g.trees[method]; root != nil {
			if r := root.find(path, c); r != nil {
				return r, nil
			}
		}
		if m := findMount(g.mounts, path); m != nil {
			return nil, m
		}
		if s.hostStrict {
			return nil, nil
		}
		c.clearParams()
		c.hostPattern = ""
	}
	if root := s.trees[method]; root != nil {
		if r := root.find(path, c); r != nil {
			return r, nil
		}
	}
	return nil, findMount(s.mounts, path)
}

// hostAllow lists the other methods that match path on g, and on the
// host-agnostic table when g falls through or is nil.
func (s *state) hostAllow(g *hostGroup, method, path string, c *Ctx) []string {
	var allow []string
	add := func(trees map[string]*node) {
		for m, root := range trees {
			if m == method || containsString(allow, m) {
				continue
			}
			if root.find(path, c) != nil {
				allow = append(allow, m)
			}
			c.clearParams()
		}
	}
	c.clearParams()
	if g != nil {
		add(g.trees)
	}
	if g == nil || !s.hostStrict {
		add(s.trees)
	}
	return allow
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (c *Ctx) clearParams() {
	for i := 0; i < c.nparams; i++ {
		c.params[i] = param{}
	}
	c.nparams = 0
}

// Host returns the request host as NormalizeHost returns it, or "" when the
// router has no Host groups or the request had no host.
func (c *Ctx) Host() string {
	c.check()
	return c.host
}

// HostPattern returns the pattern of the Host group whose route is serving,
// such as "{site}.example.com" or "*", or "" for a host-agnostic route.
func (c *Ctx) HostPattern() string {
	c.check()
	return c.hostPattern
}

// AbsURL builds the absolute URL of a named route in a Host group: its host
// with any host parameters filled, then its path as URL builds it. pairs
// name both host and path parameters. It returns an error for a route with
// no host or in the "*" group; use AbsURLOn for those.
func (rt *Router) AbsURL(name string, pairs ...string) (string, error) {
	r, ok := rt.st.names[name]
	if !ok {
		return "", fmt.Errorf("router: unknown route name %q", name)
	}
	if len(pairs)%2 != 0 {
		return "", fmt.Errorf("router: AbsURL(%q): odd number of name/value arguments", name)
	}
	g := r.host
	switch {
	case g == nil:
		return "", fmt.Errorf("router: AbsURL(%q): route has no host; use AbsURLOn", name)
	case g.pattern == "*":
		return "", fmt.Errorf("router: AbsURL(%q): route is in the \"*\" host group; use AbsURLOn", name)
	}
	host := g.pattern
	var pathPairs []string
	if g.nparams == 0 {
		pathPairs = pairs
	} else {
		values := make(map[string]string, g.nparams)
		for i := 0; i < len(pairs); i += 2 {
			if g.hasParam(pairs[i]) {
				values[pairs[i]] = pairs[i+1]
			} else {
				pathPairs = append(pathPairs, pairs[i], pairs[i+1])
			}
		}
		var b strings.Builder
		for i, l := range g.labels {
			if i > 0 {
				b.WriteByte('.')
			}
			if !l.param {
				b.WriteString(l.static)
				continue
			}
			v, ok := values[l.spec.name]
			if !ok {
				return "", fmt.Errorf("router: AbsURL(%q): missing host parameter %q", name, l.spec.name)
			}
			v = strings.ToLower(v)
			if !validLabel(v) {
				return "", fmt.Errorf("router: AbsURL(%q): host parameter %q value %q is not a DNS label", name, l.spec.name, v)
			}
			if l.spec.re != nil && !l.spec.re.MatchString(v) {
				return "", fmt.Errorf("router: AbsURL(%q): host parameter %q value %q does not match %s", name, l.spec.name, v, l.spec.expr)
			}
			b.WriteString(v)
		}
		var valid bool
		if host, valid = NormalizeHost(b.String()); !valid {
			return "", fmt.Errorf("router: AbsURL(%q): built host %q is not valid", name, b.String())
		}
	}
	path, err := rt.URL(name, pathPairs...)
	if err != nil {
		return "", err
	}
	return rt.st.scheme() + "://" + host + path, nil
}

// AbsURLOn builds the absolute URL of any named route on host, such as a
// custom domain served by a "*" group. host is normalized and may carry a
// port, which is kept. It does not check that host routes to name; pairs are
// path parameters only, as for URL.
func (rt *Router) AbsURLOn(host, name string, pairs ...string) (string, error) {
	h, port, ok := splitHost(host)
	if !ok {
		return "", fmt.Errorf("router: AbsURLOn(%q, %q): invalid host", host, name)
	}
	path, err := rt.URL(name, pairs...)
	if err != nil {
		return "", err
	}
	if port != "" {
		h += ":" + port
	}
	return rt.st.scheme() + "://" + h + path, nil
}

func hostPattern(g *hostGroup) string {
	if g == nil {
		return ""
	}
	return g.pattern
}

func (g *hostGroup) hasParam(name string) bool {
	for _, l := range g.labels {
		if l.param && l.spec.name == name {
			return true
		}
	}
	return false
}

func (s *state) scheme() string {
	if s.urlScheme == "" {
		return "https"
	}
	return s.urlScheme
}
