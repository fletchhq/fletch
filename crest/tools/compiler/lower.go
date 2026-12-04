package compiler

import (
	"encoding/json"
	"errors"
	"fmt"
	goast "go/ast"
	"go/constant"
	"go/parser"
	"go/token"
	"html"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

// The IR sits between the template tree and codegen. Every node knows how
// to print itself as plain HTML (Render) and as anchored slots (RenderSlots).
type irNode interface{ deps() depSet }

// irStatic is literal markup. live is the RenderSlots form when it differs.
type irStatic struct{ plain, live string }

// irText is a text slot. kind is "string" or "int" when the expression is
// a view field of that type, which lets codegen skip boxing it.
type irText struct {
	expr string
	pos  ast.Pos
	d    depSet
	kind string
	// value marks the content of a <textarea>: raw text, where an anchor
	// comment would be literal text. Live patches it as the element's value.
	value bool
}

type irAttr struct {
	name string
	expr string
	pos  ast.Pos
	d    depSet
	// optional is set for name?={expr}: false or "" leaves it out.
	optional bool
}

type irHandler struct {
	event string
	mods  []string
	ops   string
	act   *action
	pos   ast.Pos
}

type irOpen struct {
	tag        string
	static     string
	liveStatic string
	attrs      []*irAttr
	handlers   []*irHandler
	void       bool
	// value is set when the element's content is an irText with value set.
	value bool
}

type irIf struct {
	conds   []string
	pos     []ast.Pos
	bodies  [][]irNode
	els     []irNode
	hasElse bool
	d       depSet
}

type irFor struct {
	clause, key string
	keyLocals   []string
	pos         ast.Pos
	body        []irNode
	d           depSet
}

// irComp is a child component: a Go type with fields from attributes and
// fragments for its children and named slots, or a plugin RuntimeCall
// (expr set). spread is the {...expr} the fields start from.
type irComp struct {
	typ    string
	fields [][2]string
	slots  []compSlot
	spread string
	expr   string
	pos    ast.Pos
	d      depSet
}

// compSlot is markup passed to a component field: Children or a named slot.
type compSlot struct {
	field string
	nodes []irNode
}

// irOutlet renders a crest.Component field of the view, or fallback when
// the field is nil.
type irOutlet struct {
	field    string
	fallback []irNode
	pos      ast.Pos
	d        depSet
}

func (irStatic) deps() depSet  { return depSet{} }
func (n *irText) deps() depSet { return n.d }
func (n *irOpen) deps() depSet {
	var d depSet
	for _, a := range n.attrs {
		d.add(a.d)
	}
	for _, h := range n.handlers {
		if h.act != nil {
			d.add(h.act.deps)
		}
	}
	return d
}
func (n *irIf) deps() depSet {
	d := n.d
	for _, b := range n.bodies {
		d.add(listDeps(b))
	}
	d.add(listDeps(n.els))
	return d
}
func (n *irFor) deps() depSet  { d := n.d; d.add(listDeps(n.body)); return d }
func (n *irComp) deps() depSet { return n.d }
func (n *irOutlet) deps() depSet {
	d := n.d
	d.add(listDeps(n.fallback))
	return d
}

func listDeps(ns []irNode) depSet {
	var d depSet
	for _, n := range ns {
		d.add(n.deps())
	}
	return d
}

const maxPluginDepth = 8

// lowerScope is the lowering context: plugin expansion depth and the names
// bound by enclosing {for} headers, which shadow package-level consts.
type lowerScope struct {
	depth  int
	locals map[string]bool
}

func (s lowerScope) bind(names []string) lowerScope {
	if len(names) == 0 {
		return s
	}
	m := make(map[string]bool, len(s.locals)+len(names))
	for k := range s.locals {
		m[k] = true
	}
	for _, n := range names {
		m[n] = true
	}
	s.locals = m
	return s
}

func (u *unit) lower(nodes []ast.Node, depth int) []irNode {
	return u.lowerIn(nodes, lowerScope{depth: depth})
}

func (u *unit) lowerIn(nodes []ast.Node, sc lowerScope) []irNode {
	var out []irNode
	for _, n := range nodes {
		out = append(out, u.lowerNode(n, sc)...)
	}
	return out
}

// forLocals returns the identifiers a {for} clause binds.
func forLocals(src string) []string {
	e, err := parser.ParseExprFrom(token.NewFileSet(), "", "func(){for "+replaceSignals(src)+" {}}", parser.SkipObjectResolution)
	if err != nil {
		return nil
	}
	rs, ok := e.(*goast.FuncLit).Body.List[0].(*goast.RangeStmt)
	if !ok {
		return nil
	}
	var names []string
	for _, x := range []goast.Expr{rs.Key, rs.Value} {
		if id, ok := x.(*goast.Ident); ok && id.Name != "_" {
			names = append(names, id.Name)
		}
	}
	return names
}

// usedIdents returns the names in names that expr refers to.
func usedIdents(expr string, names []string) []string {
	e, err := parser.ParseExpr(expr)
	if err != nil {
		return nil
	}
	var used []string
	goast.Inspect(e, func(n goast.Node) bool {
		if id, ok := n.(*goast.Ident); ok && slices.Contains(names, id.Name) && !slices.Contains(used, id.Name) {
			used = append(used, id.Name)
		}
		return true
	})
	return used
}

func (u *unit) lowerNode(n ast.Node, sc lowerScope) []irNode {
	switch n := n.(type) {
	case *ast.TextNode:
		return []irNode{irStatic{plain: n.Value, live: n.Value}}
	case *ast.ExprNode:
		pos := u.at(n.Pos)
		if dir, ok := parseDirective(n); ok {
			u.report("W0307", plugin.SeverityError, pos, fmt.Sprintf("{%s %s} must come before any markup, at the top of the template", dir.kind, dir.value))
			return nil
		}
		src, d, ok := u.expr(n.Src, pos)
		if !ok {
			return nil
		}
		return []irNode{&irText{expr: src, pos: pos, d: d, kind: u.textKind(n.Src)}}
	case *ast.IfNode:
		out := &irIf{hasElse: n.HasElse}
		for _, b := range n.Branches {
			pos := u.at(b.CondPos)
			cond, d, ok := u.expr(b.Cond, pos)
			if !ok {
				return nil
			}
			out.d.add(d)
			out.conds = append(out.conds, cond)
			out.pos = append(out.pos, pos)
			out.bodies = append(out.bodies, u.lowerIn(b.Body, sc))
		}
		out.els = u.lowerIn(n.Else, sc)
		return []irNode{out}
	case *ast.ForNode:
		pos := u.at(n.ClausePos)
		clause, d, ok := u.forClause(n.Clause, pos)
		if !ok {
			return nil
		}
		out := &irFor{clause: clause, pos: pos, d: d}
		if n.Key == "" {
			u.report("W0310", plugin.SeverityWarning, u.at(n.Pos), "{for} has no key; Live diffs rows by position. Add `key <expr>`")
		} else {
			key, kd, ok := u.expr(n.Key, u.at(n.KeyPos))
			if !ok {
				return nil
			}
			out.key = key
			out.keyLocals = usedIdents(key, forLocals(n.Clause))
			out.d.add(kd)
		}
		out.body = u.lowerIn(n.Body, sc.bind(forLocals(n.Clause)))
		return []irNode{out}
	case *ast.Element:
		if p := u.c.pluginFor(n.Tag); p != nil {
			return u.lowerPlugin(n, p, sc)
		}
		if isComponentTag(n.Tag) {
			return u.lowerComponent(n, sc)
		}
		if strings.HasPrefix(n.Tag, "f:") {
			u.unregisteredElement(n)
			return nil
		}
		if q, name, ok := strings.Cut(n.Tag, "."); ok && token.IsIdentifier(q) && token.IsIdentifier(name) {
			if _, imported := u.pkg.importFor(q); imported {
				u.report("W0308", plugin.SeverityError, u.at(n.Pos), fmt.Sprintf("<%s>: %s is not exported, so it is not a component; write <%s.%s>", n.Tag, name, q, exportedField(name)))
				return nil
			}
		}
		return u.lowerElement(n, sc)
	}
	return nil
}

// isComponentTag reports whether tag names a Go type: Card, or ui.Card for
// a type of an imported package.
func isComponentTag(tag string) bool {
	q, name, ok := strings.Cut(tag, ".")
	if !ok {
		return tag != "" && unicode.IsUpper(rune(tag[0])) && !strings.Contains(tag, ":")
	}
	return token.IsIdentifier(q) && token.IsIdentifier(name) && goast.IsExported(name)
}

// builtinElements maps each built-in f: tag to the registration that
// provides it.
var builtinElements = map[string]string{
	"f:img":      "img.Element() from github.com/fletchhq/fletch/elements/img",
	"f:icon":     "icon.Element() from github.com/fletchhq/fletch/elements/icon",
	"f:markdown": "markdown.Element() from github.com/fletchhq/fletch/elements/markdown",
	"f:csrf":     "csrf.Element() from github.com/fletchhq/fletch/elements/csrf",
	"f:alpine":   "alpine.Element() from github.com/fletchhq/fletch/elements/alpine",
}

// unregisteredElement reports an f: tag that no plugin claims, which would
// otherwise reach the browser as an unknown element.
func (u *unit) unregisteredElement(el *ast.Element) {
	msg := fmt.Sprintf("<%s> is not a registered element, so it would render as literal <%s> markup; ", el.Tag, el.Tag)
	if reg, ok := builtinElements[el.Tag]; ok {
		msg += "register " + reg + " in fletch.plugins.go (crest.plugins.go for standalone Crest)"
	} else {
		msg += "the f: namespace is for element plugins: register the plugin that provides it in fletch.plugins.go (crest.plugins.go for standalone Crest), or rename the tag"
	}
	d := plugin.DiagnosticAt("W0344", plugin.SeverityError, u.at(el.Pos), msg)
	d.Fix = &plugin.Fix{Kind: "none"}
	u.diags = append(u.diags, d)
}

// at fills in the file and, for nodes a plugin built, the position of the
// element being expanded.
func (u *unit) at(p ast.Pos) ast.Pos {
	if p.Line == 0 {
		return u.fallback
	}
	if p.File == "" {
		p.File = u.file
	}
	return p
}

// Events the client runtime delegates, and the modifiers on:event.mod
// accepts: key names for keyboard events, plus prevent, stop, and self.
var (
	delegatedEvents = map[string]bool{"click": true, "dblclick": true, "submit": true, "change": true, "input": true, "keydown": true, "keyup": true, "focusin": true, "focusout": true}
	eventModifiers  = map[string]bool{"escape": true, "enter": true, "tab": true, "space": true, "up": true, "down": true, "left": true, "right": true, "delete": true, "backspace": true, "prevent": true, "stop": true, "self": true}
)

func (u *unit) lowerElement(el *ast.Element, sc lowerScope) []irNode {
	if el.Tag == "slot" {
		return u.lowerOutlet(el, sc)
	}
	open := &irOpen{tag: el.Tag, void: ast.IsVoid(el.Tag)}
	classStatic := ""
	var classParts []string
	var classDeps depSet
	var text *irText
	clientAttrs := map[string]json.RawMessage{}
	binds := map[string]int{}
	events := map[string]bool{}
	for _, a := range el.Attrs {
		pos := u.at(a.Pos)
		vpos := u.at(a.ValuePos)
		needExpr := func() bool {
			if a.Kind != ast.AttrExpr {
				u.report("W0306", plugin.SeverityError, pos, a.Name+" needs a {expression} value")
				return false
			}
			return true
		}
		if a.Spread {
			u.report("W0306", plugin.SeverityError, pos, "{...} spreads a struct into a component's props; <"+el.Tag+"> is not a component")
			continue
		}
		if a.Optional && (a.Name == "class" || a.Name == "show" || a.Name == "text" || strings.Contains(a.Name, ":")) {
			u.report("W0306", plugin.SeverityError, pos, a.Name+"?= is not supported; only plain attributes can be optional")
			continue
		}
		switch {
		case a.Name == "class" && a.Kind == ast.AttrStatic:
			classStatic = a.Value
		case a.Name == "class" && a.Kind == ast.AttrExpr:
			src, d, ok := u.expr(a.Value, vpos)
			if ok {
				classParts = append(classParts, "crest.Stringify("+src+")")
				classDeps.add(d)
			}
		case strings.HasPrefix(a.Name, "class:"):
			if !needExpr() {
				continue
			}
			src, d, ok := u.expr(a.Value, vpos)
			if ok {
				classParts = append(classParts, "crest.ClassIf("+src+", "+strconv.Quote(strings.TrimPrefix(a.Name, "class:"))+")")
				classDeps.add(d)
				if ops, ok := u.signalOps(a.Value); ok {
					clientAttrs[a.Name] = json.RawMessage(ops)
				}
			}
		case strings.HasPrefix(a.Name, "on:"):
			if !needExpr() {
				continue
			}
			parts := strings.Split(strings.TrimPrefix(a.Name, "on:"), ".")
			event, mods := parts[0], parts[1:]
			if !delegatedEvents[event] {
				u.report("W0311", plugin.SeverityWarning, pos, fmt.Sprintf("the Live runtime does not delegate %q events", event))
			}
			badMod := false
			for _, m := range mods {
				if !eventModifiers[m] {
					u.report("W0311", plugin.SeverityError, pos, fmt.Sprintf("unknown event modifier %q; use a key name (escape, enter, tab, space, up, down, left, right, delete, backspace), prevent, stop, or self", m))
					badMod = true
				}
			}
			if events[event] {
				u.report("W0304", plugin.SeverityError, pos, fmt.Sprintf("<%s> has more than one on:%s handler", el.Tag, event))
				continue
			}
			events[event] = true
			ops, act, ok := u.handler(a.Value, vpos)
			if !ok || badMod {
				continue
			}
			if act != nil && act.bare && !u.bindInput(act, vpos) {
				continue
			}
			open.handlers = append(open.handlers, &irHandler{event: event, mods: mods, ops: ops, act: act, pos: vpos})
		case a.Name == "show":
			if !needExpr() {
				continue
			}
			src, d, ok := u.expr(a.Value, vpos)
			if !ok {
				continue
			}
			open.attrs = append(open.attrs, &irAttr{name: "hidden", expr: "!(" + src + ")", pos: vpos, d: d})
			if ops, ok := u.signalOps(a.Value); ok {
				open.liveStatic += ` data-f-show="` + html.EscapeString(ops) + `"`
			}
		case a.Name == "text":
			if !needExpr() {
				continue
			}
			src, d, ok := u.expr(a.Value, vpos)
			if !ok {
				continue
			}
			text = &irText{expr: src, pos: vpos, d: d, kind: u.textKind(a.Value)}
			if ops, ok := u.signalOps(a.Value); ok {
				open.liveStatic += ` data-f-text="` + html.EscapeString(ops) + `"`
			}
		case strings.HasPrefix(a.Name, "bind:"):
			prop := strings.TrimPrefix(a.Name, "bind:")
			if prop != "value" && prop != "checked" {
				u.report("W0309", plugin.SeverityError, pos, "bind: supports value and checked, not "+prop)
				continue
			}
			if !needExpr() {
				continue
			}
			s, ok := u.signalRef(a.Value, vpos)
			if !ok {
				continue
			}
			binds[prop] = s.id
			get := u.typ.recv + "." + s.field + ".Get()"
			var d depSet
			d.field(s.field)
			if prop == "value" && el.Tag == "textarea" {
				text = &irText{expr: get, pos: vpos, d: d}
				continue
			}
			open.attrs = append(open.attrs, &irAttr{name: prop, expr: get, pos: vpos, d: d})
		case a.Kind == ast.AttrStatic:
			open.static += " " + a.Name + `="` + html.EscapeString(a.Value) + `"`
		case a.Kind == ast.AttrBare:
			open.static += " " + a.Name
		case isEventAttr(a.Name):
			u.report("W0313", plugin.SeverityError, pos, fmt.Sprintf("dynamic %s is not allowed: inline event handlers run as script; use on:%s={...}", a.Name, strings.ToLower(a.Name[2:])))
		case isAlpineDirective(a.Name):
			u.report("W0313", plugin.SeverityError, pos, fmt.Sprintf("dynamic %s is not allowed: Alpine evaluates it as JavaScript, so a Go value there is script injection; pass data in a data-* attribute or with $fletch.signal", a.Name))
		case strings.EqualFold(a.Name, "srcdoc"):
			u.report("W0313", plugin.SeverityError, pos, "dynamic "+a.Name+" is not allowed: its document runs its own scripts; use a static srcdoc or src")
		default:
			src, d, ok := u.expr(a.Value, vpos)
			if ok {
				open.attrs = append(open.attrs, &irAttr{name: a.Name, expr: src, pos: vpos, d: d, optional: a.Optional})
				if ops, ok := u.signalOps(a.Value); ok {
					clientAttrs[a.Name] = json.RawMessage(ops)
				}
			}
		}
	}
	if len(classParts) > 0 {
		args := append([]string{strconv.Quote(classStatic)}, classParts...)
		open.attrs = append([]*irAttr{{name: "class", expr: "crest.ClassList(" + strings.Join(args, ", ") + ")", pos: u.at(el.Pos), d: classDeps}}, open.attrs...)
	} else if classStatic != "" {
		open.static = ` class="` + html.EscapeString(classStatic) + `"` + open.static
	}
	if len(clientAttrs) > 0 {
		b, _ := json.Marshal(clientAttrs)
		open.liveStatic += ` data-f-attr="` + html.EscapeString(string(b)) + `"`
	}
	if len(binds) > 0 {
		b, _ := json.Marshal(binds)
		open.liveStatic += ` data-f-bind="` + html.EscapeString(string(b)) + `"`
	}
	if el.Tag == "form" {
		u.checkFormFields(el, open)
	}
	out := []irNode{open}
	if open.void {
		if text != nil {
			u.report("W0306", plugin.SeverityError, u.at(el.Pos), "text= needs an element with content, not <"+el.Tag+">")
		}
		return out
	}
	if text != nil {
		if hasContent(el.Children) {
			u.report("W0306", plugin.SeverityWarning, u.at(el.Pos), "text= replaces the children of <"+el.Tag+">")
		}
		if el.Tag == "textarea" {
			text.value, open.value = true, true
			// The HTML parser drops one newline right after <textarea>, so
			// a value that starts with a newline needs one in front of it.
			out = append(out, irStatic{plain: "\n", live: "\n"})
		}
		out = append(out, text)
		return append(out, irStatic{plain: "</" + el.Tag + ">", live: "</" + el.Tag + ">"})
	}
	children := el.Children
	if el.Tag == "table" {
		children = wrapTableRows(children)
	}
	out = append(out, u.lowerIn(children, sc)...)
	return append(out, irStatic{plain: "</" + el.Tag + ">", live: "</" + el.Tag + ">"})
}

// isEventAttr reports whether name is an inline event handler attribute
// such as onclick.
func isEventAttr(name string) bool {
	return len(name) > 2 && strings.EqualFold(name[:2], "on")
}

// isAlpineDirective reports whether Alpine.js evaluates the value of
// attribute name as an expression: x-*, @event, and :attr, except
// x-transition and x-ref, whose values are class lists and names.
func isAlpineDirective(name string) bool {
	switch {
	case strings.HasPrefix(name, "@"), strings.HasPrefix(name, ":"):
		return true
	case strings.HasPrefix(name, "x-transition"), name == "x-ref":
		return false
	}
	return strings.HasPrefix(name, "x-")
}

func hasContent(nodes []ast.Node) bool {
	for _, n := range nodes {
		if t, ok := n.(*ast.TextNode); !ok || strings.TrimSpace(t.Value) != "" {
			return true
		}
	}
	return false
}

// lowerOutlet lowers <slot /> or <slot name="x">fallback</slot>: it
// renders the view's Children (or X) field, or the fallback when it is nil.
func (u *unit) lowerOutlet(el *ast.Element, sc lowerScope) []irNode {
	pos := u.at(el.Pos)
	field := "Children"
	if a := el.Attr("name"); a != nil {
		if a.Kind != ast.AttrStatic || a.Value == "" {
			u.report("W0308", plugin.SeverityError, pos, `<slot name> must be a literal, such as <slot name="header">`)
			return nil
		}
		field = exportedField(a.Value)
	}
	if u.typ.isStruct {
		if _, ok := u.typ.field(field); !ok {
			d := plugin.DiagnosticAt("W0308", plugin.SeverityError, pos, fmt.Sprintf("<slot> renders %s.%s, which is not a field; declare %s crest.Component", u.typ.name, field, field))
			d.Fix = &plugin.Fix{Kind: "none"}
			u.diags = append(u.diags, d)
			return nil
		}
	}
	var d depSet
	d.field(field)
	return []irNode{&irOutlet{field: field, fallback: u.lowerIn(el.Children, sc), pos: pos, d: d}}
}

// wrapTableRows puts each {for} or {if} that yields <tr> directly under
// <table> into its own <tbody>. Otherwise the HTML parser keeps the slot's
// open anchor in <table> and moves the rows and close anchor into an
// implied <tbody>, splitting the anchor pair.
func wrapTableRows(nodes []ast.Node) []ast.Node {
	out := make([]ast.Node, len(nodes))
	for i, n := range nodes {
		out[i] = n
		switch n.(type) {
		case *ast.ForNode, *ast.IfNode:
			if yieldsRow([]ast.Node{n}) {
				out[i] = &ast.Element{Pos: n.Position(), Tag: "tbody", Children: []ast.Node{n}}
			}
		}
	}
	return out
}

func yieldsRow(nodes []ast.Node) bool {
	for _, n := range nodes {
		switch n := n.(type) {
		case *ast.Element:
			if n.Tag == "tr" {
				return true
			}
		case *ast.ForNode:
			if yieldsRow(n.Body) {
				return true
			}
		case *ast.IfNode:
			for _, b := range n.Branches {
				if yieldsRow(b.Body) {
					return true
				}
			}
			if yieldsRow(n.Else) {
				return true
			}
		}
	}
	return false
}

func exportedField(attr string) string {
	var b strings.Builder
	up := true
	for _, r := range attr {
		if r == '-' || r == '_' {
			up = true
			continue
		}
		if up {
			r = unicode.ToUpper(r)
			up = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// commonInitialisms are the Go initialisms a prop name maps to in upper
// case when the component's fields are not known.
var commonInitialisms = map[string]bool{
	"acl": true, "api": true, "ascii": true, "cpu": true, "css": true, "csrf": true, "dns": true, "eof": true,
	"guid": true, "html": true, "http": true, "https": true, "id": true, "ip": true, "json": true, "rpc": true,
	"sql": true, "svg": true, "tcp": true, "tls": true, "ttl": true, "udp": true, "ui": true, "uid": true,
	"uri": true, "url": true, "utf8": true, "uuid": true, "xml": true, "xsrf": true, "xss": true,
}

// initialismField is the Go field name for attr by Go naming rules:
// data-id is DataID and image-url is ImageURL.
func initialismField(attr string) string {
	var b strings.Builder
	for _, part := range strings.FieldsFunc(attr, func(r rune) bool { return r == '-' || r == '_' }) {
		if commonInitialisms[strings.ToLower(part)] {
			b.WriteString(strings.ToUpper(part))
			continue
		}
		b.WriteString(exportedField(part))
	}
	return b.String()
}

// propField maps a prop or slot name to a field of t: the exact exported
// form first, else the one field equal to it ignoring case, '-' and '_'
// (id is ID, aria-label is AriaLabel). Without t it uses initialismField.
// It returns the candidates when more than one field matches.
func propField(t *typeInfo, attr string) (string, []string) {
	if t == nil {
		return initialismField(attr), nil
	}
	if f := exportedField(attr); f != "" {
		if _, ok := t.field(f); ok {
			return f, nil
		}
	}
	flat := strings.NewReplacer("-", "", "_", "").Replace(attr)
	var hits []string
	for _, f := range t.fields {
		if strings.EqualFold(strings.ReplaceAll(f.name, "_", ""), flat) {
			hits = append(hits, f.name)
		}
	}
	if len(hits) == 1 {
		return hits[0], nil
	}
	return "", hits
}

// componentType resolves a component tag, Name or pkg.Name, to the struct
// it builds, following aliases, and records the import a qualified tag
// needs. goType is the tag as generated code must spell it. t is nil when
// the struct is not visible; ok is false after an error.
func (u *unit) componentType(tag string, at ast.Pos) (t *typeInfo, goType string, ok bool) {
	q, name, qualified := strings.Cut(tag, ".")
	if !qualified {
		return structType(u.pkg.resolve(u.pkg.types[tag])), tag, true
	}
	im, found := u.pkg.importFor(q)
	if !found {
		u.report("W0308", plugin.SeverityError, at, fmt.Sprintf("<%s>: no Go file of package %s imports a package named %s; import it in a .go file next to the template (a blank import _ \"path\" is enough)", tag, u.pkg.name, q))
		return nil, "", false
	}
	alias := ""
	if im.name != "" && im.name != "_" {
		alias = im.name
	}
	goType = u.addImport(im.path, alias, q) + "." + name
	dep := u.pkg.dep(im.path)
	if dep == nil {
		return nil, goType, true
	}
	ti := dep.types[name]
	if ti == nil {
		u.report("W0308", plugin.SeverityError, at, fmt.Sprintf("<%s>: package %s (%s) has no type %s; exported struct types: %s", tag, dep.name, im.path, name, strings.Join(dep.exportedStructs(), ", ")))
		return nil, "", false
	}
	return structType(dep.resolve(ti)), goType, true
}

// addImport records path under alias ("" for the package's own name, which
// is ident) unless an earlier tag recorded it, and returns the identifier the
// generated file refers to the package by. Two Go files may import one path
// under different names; the generated file has one import of it.
func (u *unit) addImport(path, alias, ident string) string {
	if prev, ok := u.imports[path]; ok {
		if prev == "" {
			return u.importIdent[path]
		}
		return prev
	}
	u.imports[path] = alias
	if alias != "" {
		return alias
	}
	if u.importIdent == nil {
		u.importIdent = map[string]string{}
	}
	u.importIdent[path] = ident
	return ident
}

func structType(t *typeInfo) *typeInfo {
	if t != nil && t.isStruct {
		return t
	}
	return nil
}

func (u *unit) lowerComponent(el *ast.Element, sc lowerScope) []irNode {
	c := &irComp{pos: u.at(el.Pos)}
	target, goType, ok := u.componentType(el.Tag, c.pos)
	if !ok {
		return nil
	}
	c.typ = goType
	checkField := func(name string, at ast.Pos, what string) (string, bool) {
		field, hits := propField(target, name)
		switch {
		case field != "":
			return field, true
		case len(hits) > 1:
			u.report("W0308", plugin.SeverityError, at, fmt.Sprintf("%s matches more than one field of %s: %s; write the field name exactly", what, el.Tag, strings.Join(hits, ", ")))
		case target == nil:
			u.report("W0308", plugin.SeverityError, at, fmt.Sprintf("%s does not name a Go field", what))
		default:
			u.report("W0308", plugin.SeverityError, at, fmt.Sprintf("%s: %s is not a field of %s; fields: %s", what, exportedField(name), el.Tag, strings.Join(target.fieldNames(), ", ")))
		}
		return "", false
	}
	for _, a := range el.Attrs {
		if a.Spread {
			if c.spread != "" {
				u.report("W0308", plugin.SeverityError, u.at(a.Pos), fmt.Sprintf("<%s> has more than one {...} spread", el.Tag))
				continue
			}
			src, d, ok := u.expr(a.Value, u.at(a.ValuePos))
			if ok {
				c.d.add(d)
				c.spread = src
			}
			continue
		}
		if a.Optional {
			u.report("W0306", plugin.SeverityError, u.at(a.Pos), fmt.Sprintf("prop %s?= is not supported: a component prop is a struct field and is always set", a.Name))
			continue
		}
		field, ok := checkField(a.Name, u.at(a.Pos), "prop "+a.Name)
		if !ok {
			continue
		}
		var v string
		switch a.Kind {
		case ast.AttrStatic:
			v = strconv.Quote(a.Value)
		case ast.AttrBare:
			v = "true"
		default:
			src, d, ok := u.expr(a.Value, u.at(a.ValuePos))
			if !ok {
				continue
			}
			c.d.add(d)
			v = src
		}
		c.fields = append(c.fields, [2]string{field, v})
	}
	var rest []ast.Node
	for _, n := range el.Children {
		ch, ok := n.(*ast.Element)
		name, named := "", false
		if ok {
			name, named = strings.CutPrefix(ch.Tag, "slot:")
		}
		if !named {
			rest = append(rest, n)
			continue
		}
		field, ok := checkField(name, u.at(ch.Pos), "slot "+name)
		if !ok {
			continue
		}
		body := u.lowerIn(ch.Children, sc)
		c.d.add(listDeps(body))
		c.slots = append(c.slots, compSlot{field: field, nodes: body})
	}
	if hasContent(rest) {
		if field, ok := checkField("Children", c.pos, "children"); ok {
			body := u.lowerIn(rest, sc)
			c.d.add(listDeps(body))
			c.slots = append(c.slots, compSlot{field: field, nodes: body})
		}
	}
	return []irNode{c}
}

// staticValue reports whether an attribute is a compile-time constant and
// returns its value. A {expr} built from Go literals and package-level
// consts counts as static, unless it names a loop-local variable.
func (u *unit) staticValue(a *ast.Attribute, locals map[string]bool) (string, bool) {
	switch a.Kind {
	case ast.AttrStatic:
		return a.Value, true
	case ast.AttrBare:
		return "true", true
	}
	e, err := parser.ParseExpr(a.Value)
	if err != nil {
		return "", false
	}
	shadowed := false
	goast.Inspect(e, func(n goast.Node) bool {
		if id, ok := n.(*goast.Ident); ok && locals[id.Name] {
			shadowed = true
		}
		return !shadowed
	})
	if shadowed {
		return "", false
	}
	v, ok := evalConst(e, -1, func(name string) (constant.Value, bool) {
		c, ok := u.pkg.consts[name]
		return c, ok
	})
	if !ok {
		return "", false
	}
	switch v.Kind() {
	case constant.String:
		return constant.StringVal(v), true
	case constant.Bool:
		return strconv.FormatBool(constant.BoolVal(v)), true
	case constant.Int:
		return v.ExactString(), true
	case constant.Float:
		f, _ := constant.Float64Val(v)
		return strconv.FormatFloat(f, 'g', -1, 64), true
	}
	return "", false
}

func checkStatic(spec plugin.AttrSpec, v string) string {
	switch spec.Type {
	case plugin.Int:
		if _, err := strconv.Atoi(v); err != nil {
			return fmt.Sprintf("must be an integer, got %q", v)
		}
	case plugin.Bool:
		if v != "true" && v != "false" {
			return fmt.Sprintf("must be true or false, got %q", v)
		}
	case plugin.Enum:
		if !slices.Contains(spec.Enum, v) {
			return fmt.Sprintf("must be one of %s, got %q", strings.Join(spec.Enum, ", "), v)
		}
	case plugin.URL:
		if _, err := url.Parse(v); err != nil {
			return fmt.Sprintf("must be a URL: %v", err)
		}
	}
	return ""
}

// lowerPlugin validates el against the plugin's ElementSpec, fills in
// defaults, runs Build, and lowers its Result.
func (u *unit) lowerPlugin(el *ast.Element, p plugin.ElementPlugin, sc lowerScope) []irNode {
	spec := p.Spec()
	elPos := u.at(el.Pos)
	if sc.depth >= maxPluginDepth {
		u.report("W0342", plugin.SeverityError, elPos, fmt.Sprintf("plugin expansion of <%s> nested deeper than %d", el.Tag, maxPluginDepth))
		return nil
	}
	if isComponentTag(el.Tag) {
		if ti, ok := u.pkg.types[el.Tag]; ok {
			d := plugin.DiagnosticAt("W0330", plugin.SeverityError, elPos,
				fmt.Sprintf("<%s> is a registered plugin element but Go type %s is declared at %s; rename the type", el.Tag, el.Tag, ti.pos))
			u.diags = append(u.diags, d)
		}
	}
	specs := map[string]plugin.AttrSpec{}
	var names []string
	for _, a := range spec.Attrs {
		specs[a.Name] = a
		names = append(names, a.Name)
	}
	clone := *el
	clone.Attrs = nil
	ok := true
	dynamic := false
	seen := map[string]bool{}
	for _, a := range el.Attrs {
		pos := u.at(a.Pos)
		if a.Spread || a.Optional {
			u.report("W0331", plugin.SeverityError, pos, fmt.Sprintf("<%s> is an element plugin; it takes neither {...} spreads nor optional ?= attributes", el.Tag))
			ok = false
			continue
		}
		as, known := specs[a.Name]
		if !known {
			u.report("W0331", plugin.SeverityError, pos, fmt.Sprintf("unknown attribute %q on <%s>; allowed: %s", a.Name, el.Tag, strings.Join(names, ", ")))
			ok = false
			continue
		}
		seen[a.Name] = true
		if v, static := u.staticValue(a, sc.locals); static {
			if msg := checkStatic(as, v); msg != "" {
				u.report("W0331", plugin.SeverityError, u.at(a.ValuePos), fmt.Sprintf("attribute %s of <%s> %s", a.Name, el.Tag, msg))
				ok = false
				continue
			}
			c := *a
			c.Kind, c.Value = ast.AttrStatic, v
			clone.Attrs = append(clone.Attrs, &c)
			continue
		}
		dynamic = true
		if spec.Mode == plugin.StaticOnly {
			d := plugin.DiagnosticAt("W0332", plugin.SeverityError, u.at(a.ValuePos),
				fmt.Sprintf("attribute %s of <%s> must be a constant: the element is static-only", a.Name, el.Tag))
			d.Fix = &plugin.Fix{Kind: "none"}
			u.diags = append(u.diags, d)
			ok = false
			continue
		}
		clone.Attrs = append(clone.Attrs, a)
	}
	for _, as := range spec.Attrs {
		if seen[as.Name] {
			continue
		}
		if as.Required {
			d := plugin.DiagnosticAt("W0331", plugin.SeverityError, elPos, fmt.Sprintf("<%s> is missing required attribute %q", el.Tag, as.Name))
			d.Fix = &plugin.Fix{Kind: "edit", File: elPos.File, Line: elPos.Line, Col: elPos.Col + 1 + len(el.Tag), Insert: " " + as.Name + `=""`}
			u.diags = append(u.diags, d)
			ok = false
			continue
		}
		if as.Default != "" {
			clone.Attrs = append(clone.Attrs, ast.Attr(as.Name, as.Default))
		}
	}
	if !ok {
		return nil
	}

	saved := u.fallback
	u.fallback = elPos
	defer func() { u.fallback = saved }()

	bc := &plugin.BuildContext{
		File:  u.file,
		Sink:  u.c.sink,
		Cache: u.c.cache,
		Has:   func(tag string) bool { return u.c.pluginFor(tag) != nil },
		Report: func(d plugin.Diagnostic) {
			if d.File == "" {
				d.File, d.Line, d.Col = elPos.File, elPos.Line, elPos.Col
			}
			u.diags = append(u.diags, d)
		},
	}
	res, err := p.Build(u.ctx, bc, &clone)
	if err != nil {
		pos := elPos
		var pe *ast.Error
		if errors.As(err, &pe) {
			pos = u.at(pe.Pos)
			err = errors.New(pe.Msg)
		}
		u.report("W0340", plugin.SeverityError, pos, fmt.Sprintf("<%s>: %v", el.Tag, err))
		return nil
	}
	set := 0
	for _, b := range []bool{res.HTML != "", res.Crest != nil, res.Call != nil} {
		if b {
			set++
		}
	}
	if set != 1 {
		u.report("W0341", plugin.SeverityError, elPos, fmt.Sprintf("plugin for <%s> must set exactly one of HTML, Crest, or Call", el.Tag))
		return nil
	}
	if dynamic && res.Call == nil {
		u.report("W0341", plugin.SeverityError, elPos, fmt.Sprintf("plugin for <%s> got dynamic attributes but returned no RuntimeCall", el.Tag))
		return nil
	}
	u.assets = append(u.assets, res.Assets...)
	for range res.Assets {
		u.assetPos = append(u.assetPos, elPos)
	}
	switch {
	case res.HTML != "":
		return []irNode{irStatic{plain: res.HTML, live: res.HTML}}
	case res.Crest != nil:
		sc.depth++
		return u.lowerIn(res.Crest, sc)
	}
	for _, imp := range res.Call.Imports {
		u.imports[imp] = ""
	}
	fset := token.NewFileSet()
	src := printNode(fset, res.Call.Expr)
	e, err := parser.ParseExpr(src)
	if err != nil {
		u.report("W0341", plugin.SeverityError, elPos, fmt.Sprintf("plugin for <%s> returned an invalid RuntimeCall: %v", el.Tag, err))
		return nil
	}
	d := u.rewrite(e, elPos)
	return []irNode{&irComp{expr: printNode(token.NewFileSet(), e), pos: elPos, d: d}}
}
