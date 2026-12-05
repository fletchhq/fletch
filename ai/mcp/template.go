package mcp

import (
	"net/url"
	"strings"
)

// templatePart is a literal, or a variable when name is set.
type templatePart struct {
	literal  string
	name     string
	reserved bool // {+name}: may span '/'
}

func parseTemplate(tmpl string) []templatePart {
	var parts []templatePart
	for tmpl != "" {
		i := strings.IndexByte(tmpl, '{')
		j := strings.IndexByte(tmpl, '}')
		if i < 0 || j < i {
			parts = append(parts, templatePart{literal: tmpl})
			break
		}
		if i > 0 {
			parts = append(parts, templatePart{literal: tmpl[:i]})
		}
		name := tmpl[i+1 : j]
		p := templatePart{name: name}
		if strings.HasPrefix(name, "+") {
			p.name, p.reserved = name[1:], true
		}
		parts = append(parts, p)
		tmpl = tmpl[j+1:]
	}
	return parts
}

// matchTemplate matches uri against a level-1/2 URI template and returns
// the unescaped variables.
func matchTemplate(tmpl, uri string) (map[string]string, bool) {
	parts := parseTemplate(tmpl)
	vars := map[string]string{}
	rest := uri
	for i, p := range parts {
		if p.name == "" {
			if !strings.HasPrefix(rest, p.literal) {
				return nil, false
			}
			rest = rest[len(p.literal):]
			continue
		}
		end := len(rest)
		if i+1 < len(parts) && parts[i+1].name == "" {
			k := strings.Index(rest, parts[i+1].literal)
			if k < 0 {
				return nil, false
			}
			end = k
		}
		v := rest[:end]
		if v == "" || (!p.reserved && strings.Contains(v, "/")) {
			return nil, false
		}
		u, err := url.PathUnescape(v)
		if err != nil {
			return nil, false
		}
		vars[p.name] = u
		rest = rest[end:]
	}
	return vars, rest == ""
}

// expandTemplate fills a URI template; {var} values are escaped, {+var}
// values keep '/'.
func expandTemplate(tmpl string, vars map[string]string) string {
	var b strings.Builder
	for _, p := range parseTemplate(tmpl) {
		switch {
		case p.name == "":
			b.WriteString(p.literal)
		case p.reserved:
			segs := strings.Split(vars[p.name], "/")
			for i, s := range segs {
				segs[i] = url.PathEscape(s)
			}
			b.WriteString(strings.Join(segs, "/"))
		default:
			b.WriteString(url.PathEscape(vars[p.name]))
		}
	}
	return b.String()
}
