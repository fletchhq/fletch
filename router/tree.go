package router

import (
	"fmt"
	"strings"
)

// node is one vertex of a per-method radix tree. Static children are found by
// first byte; a single {param} child covers one whole path segment.
type node struct {
	prefix   string
	indices  string
	children []*node
	param    *node
	name     string
	route    *route
}

// parsePattern validates pattern and returns its parameter names in order.
// A parameter must fill a whole segment: "/users/{id}", not "/u{id}".
func parsePattern(pattern string) ([]string, error) {
	if pattern == "" || pattern[0] != '/' {
		return nil, fmt.Errorf("pattern %q must start with /", pattern)
	}
	var names []string
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '{':
			end := strings.IndexByte(pattern[i:], '}')
			if end < 0 {
				return nil, fmt.Errorf("pattern %q: unclosed {", pattern)
			}
			end += i
			name := pattern[i+1 : end]
			if name == "" || strings.ContainsAny(name, "{/") {
				return nil, fmt.Errorf("pattern %q: bad parameter name %q", pattern, name)
			}
			if pattern[i-1] != '/' || (end+1 < len(pattern) && pattern[end+1] != '/') {
				return nil, fmt.Errorf("pattern %q: {%s} must fill a whole segment", pattern, name)
			}
			for _, n := range names {
				if n == name {
					return nil, fmt.Errorf("pattern %q: duplicate parameter {%s}", pattern, name)
				}
			}
			names = append(names, name)
			i = end
		case '}':
			return nil, fmt.Errorf("pattern %q: unmatched }", pattern)
		}
	}
	if len(names) > maxParams {
		return nil, fmt.Errorf("pattern %q: more than %d parameters", pattern, maxParams)
	}
	return names, nil
}

func (n *node) insert(pattern string, rt *route) error {
	for {
		if pattern == "" {
			if n.route != nil {
				return fmt.Errorf("duplicate route %s %s", rt.info.Method, rt.info.Pattern)
			}
			n.route = rt
			return nil
		}
		if pattern[0] == '{' {
			end := strings.IndexByte(pattern, '}')
			name := pattern[1:end]
			if n.param == nil {
				n.param = &node{name: name}
			} else if n.param.name != name {
				return fmt.Errorf("route %s %s: parameter {%s} conflicts with {%s} at the same position",
					rt.info.Method, rt.info.Pattern, name, n.param.name)
			}
			n = n.param
			pattern = pattern[end+1:]
			continue
		}
		lit := pattern
		if i := strings.IndexByte(pattern, '{'); i >= 0 {
			lit = pattern[:i]
		}
		idx := strings.IndexByte(n.indices, lit[0])
		if idx < 0 {
			child := &node{prefix: lit}
			n.indices += lit[:1]
			n.children = append(n.children, child)
			n = child
			pattern = pattern[len(lit):]
			continue
		}
		child := n.children[idx]
		l := commonPrefix(lit, child.prefix)
		if l < len(child.prefix) {
			split := &node{
				prefix:   child.prefix[:l],
				indices:  child.prefix[l : l+1],
				children: []*node{child},
			}
			child.prefix = child.prefix[l:]
			n.children[idx] = split
			child = split
		}
		n = child
		pattern = pattern[l:]
	}
}

func commonPrefix(a, b string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return i
}

// find matches path below n, whose own prefix is already consumed. Static
// children are tried before the parameter child, so /users/me beats
// /users/{id}. Captures are written to c.
func (n *node) find(path string, c *Ctx) *route {
	if path == "" {
		return n.route
	}
	if i := strings.IndexByte(n.indices, path[0]); i >= 0 {
		child := n.children[i]
		if strings.HasPrefix(path, child.prefix) {
			if rt := child.find(path[len(child.prefix):], c); rt != nil {
				return rt
			}
		}
	}
	if n.param != nil {
		end := strings.IndexByte(path, '/')
		if end < 0 {
			end = len(path)
		}
		if end > 0 {
			c.params[c.nparams] = param{name: n.param.name, value: path[:end]}
			c.nparams++
			if rt := n.param.find(path[end:], c); rt != nil {
				return rt
			}
			c.nparams--
			c.params[c.nparams] = param{}
		}
	}
	return nil
}
