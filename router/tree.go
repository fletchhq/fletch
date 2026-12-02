package router

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// node is one vertex of a per-method radix tree. Static children are found by
// first byte; parameter children cover one path segment, or the rest of the
// path for a catch-all, and are tried in priority order.
type node struct {
	prefix   string
	indices  string
	children []*node
	params   []*node
	spec     paramSpec
	route    *route
}

// paramSpec is one parameter of a pattern: {name}, {name:regexp},
// {name}suffix, or a trailing {name...}.
type paramSpec struct {
	name     string
	expr     string
	re       *regexp.Regexp
	suffix   string
	catchAll bool
}

// rank orders parameter children: a static suffix first (longer first), then
// a constraint, then a plain parameter, then a catch-all.
func (p paramSpec) rank() int {
	switch {
	case p.suffix != "":
		return 0
	case p.re != nil:
		return 1
	case p.catchAll:
		return 3
	}
	return 2
}

func (p paramSpec) sameShape(q paramSpec) bool {
	return p.expr == q.expr && p.suffix == q.suffix && p.catchAll == q.catchAll
}

// paramClose returns the index of the } that closes the { at pattern[i],
// counting nested braces so a constraint such as [0-9]{3} stays whole.
func paramClose(pattern string, i int) int {
	depth := 0
	for j := i; j < len(pattern); j++ {
		switch pattern[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return j
			}
		}
	}
	return -1
}

// scanParam reads the parameter starting at pattern[i] == '{' and any static
// suffix after it in the same segment. next is the index after the suffix.
func scanParam(pattern string, i int) (spec paramSpec, next int, err error) {
	end := paramClose(pattern, i)
	if end < 0 {
		return spec, 0, fmt.Errorf("pattern %q: unclosed {", pattern)
	}
	name, expr, hasExpr := strings.Cut(pattern[i+1:end], ":")
	if base, ok := strings.CutSuffix(name, "..."); ok {
		spec.catchAll = true
		name = base
	}
	if name == "" || strings.ContainsAny(name, "{}/") {
		return spec, 0, fmt.Errorf("pattern %q: bad parameter name %q", pattern, pattern[i+1:end])
	}
	spec.name = name
	if hasExpr {
		if spec.catchAll || expr == "" {
			return spec, 0, fmt.Errorf("pattern %q: bad constraint on {%s}", pattern, name)
		}
		re, err := regexp.Compile("^(?:" + expr + ")$")
		if err != nil {
			return spec, 0, fmt.Errorf("pattern %q: constraint on {%s}: %v", pattern, name, err)
		}
		spec.expr, spec.re = expr, re
	}
	next = end + 1
	for next < len(pattern) && pattern[next] != '/' {
		next++
	}
	spec.suffix = pattern[end+1 : next]
	if strings.ContainsAny(spec.suffix, "{}") {
		return spec, 0, fmt.Errorf("pattern %q: one parameter per segment", pattern)
	}
	if spec.catchAll && (next != len(pattern) || spec.suffix != "") {
		return spec, 0, fmt.Errorf("pattern %q: {%s...} must end the pattern", pattern, name)
	}
	return spec, next, nil
}

// parsePattern validates pattern and returns its parameters in order. A
// parameter starts a segment and may be followed by a static suffix
// ("/{token}.gif"); only a trailing {name...} spans segments.
func parsePattern(pattern string) ([]paramSpec, error) {
	if pattern == "" || pattern[0] != '/' {
		return nil, fmt.Errorf("pattern %q must start with /", pattern)
	}
	var specs []paramSpec
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '{':
			spec, next, err := scanParam(pattern, i)
			if err != nil {
				return nil, err
			}
			if pattern[i-1] != '/' {
				return nil, fmt.Errorf("pattern %q: {%s} must start a segment", pattern, spec.name)
			}
			for _, s := range specs {
				if s.name == spec.name {
					return nil, fmt.Errorf("pattern %q: duplicate parameter {%s}", pattern, spec.name)
				}
			}
			specs = append(specs, spec)
			i = next - 1
		case '}':
			return nil, fmt.Errorf("pattern %q: unmatched }", pattern)
		}
	}
	if len(specs) > maxParams {
		return nil, fmt.Errorf("pattern %q: more than %d parameters", pattern, maxParams)
	}
	return specs, nil
}

func paramNames(specs []paramSpec) []string {
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.name
	}
	return names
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
			spec, next, err := scanParam(pattern, 0)
			if err != nil {
				return err
			}
			child, err := n.paramChild(spec, rt)
			if err != nil {
				return err
			}
			n = child
			pattern = pattern[next:]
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

// paramChild returns the child for spec, adding it in priority order. Two
// parameters of the same shape at one position must share a name.
func (n *node) paramChild(spec paramSpec, rt *route) (*node, error) {
	for _, p := range n.params {
		if !p.spec.sameShape(spec) {
			continue
		}
		if p.spec.name != spec.name {
			return nil, fmt.Errorf("route %s %s: parameter {%s} conflicts with {%s} at the same position",
				rt.info.Method, rt.info.Pattern, spec.name, p.spec.name)
		}
		return p, nil
	}
	child := &node{spec: spec}
	i := len(n.params)
	for i > 0 && after(n.params[i-1].spec, spec) {
		i--
	}
	n.params = slices.Insert(n.params, i, child)
	return child, nil
}

// after reports whether a should be tried after b.
func after(a, b paramSpec) bool {
	if a.rank() != b.rank() {
		return a.rank() > b.rank()
	}
	return len(a.suffix) < len(b.suffix)
}

func commonPrefix(a, b string) int {
	i := 0
	for i < len(a) && i < len(b) && a[i] == b[i] {
		i++
	}
	return i
}

// find matches path below n, whose own prefix is already consumed. Static
// children are tried before parameter children, so /users/me beats
// /users/{id}, and a one-segment parameter beats a catch-all. Captures are
// written to c.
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
	if len(n.params) == 0 {
		return nil
	}
	end := strings.IndexByte(path, '/')
	if end < 0 {
		end = len(path)
	}
	for _, p := range n.params {
		if p.spec.catchAll {
			if p.route != nil {
				c.params[c.nparams] = param{name: p.spec.name, value: path}
				c.nparams++
				return p.route
			}
			continue
		}
		value := path[:end]
		if p.spec.suffix != "" {
			v, ok := strings.CutSuffix(value, p.spec.suffix)
			if !ok {
				continue
			}
			value = v
		}
		if value == "" || p.spec.re != nil && !p.spec.re.MatchString(value) {
			continue
		}
		c.params[c.nparams] = param{name: p.spec.name, value: value}
		c.nparams++
		if rt := p.find(path[end:], c); rt != nil {
			return rt
		}
		c.nparams--
		c.params[c.nparams] = param{}
	}
	return nil
}
