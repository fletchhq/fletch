package compiler

import (
	"errors"
	"fmt"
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

type irText struct {
	expr string
	pos  ast.Pos
	d    depSet
}

type irAttr struct {
	name string
	expr string
	pos  ast.Pos
	d    depSet
}

type irHandler struct {
	event string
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
	pos         ast.Pos
	body        []irNode
	d           depSet
}

// irComp is a child component: a Go type with fields from attributes, or
// a plugin RuntimeCall (expr set).
type irComp struct {
	typ      string
	fields   [][2]string
	children []irNode
	expr     string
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
func (n *irFor) deps() depSet { d := n.d; d.add(listDeps(n.body)); return d }
func (n *irComp) deps() depSet {
	d := n.d
	d.add(listDeps(n.children))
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

func (u *unit) lower(nodes []ast.Node, depth int) []irNode {
	var out []irNode
	for _, n := range nodes {
		out = append(out, u.lowerNode(n, depth)...)
	}
	return out
}

func (u *unit) lowerNode(n ast.Node, depth int) []irNode {
	switch n := n.(type) {
	case *ast.TextNode:
		return []irNode{irStatic{plain: n.Value, live: n.Value}}
	case *ast.ExprNode:
		pos := u.at(n.Pos)
		src, d, ok := u.expr(n.Src, pos)
		if !ok {
			return nil
		}
		return []irNode{&irText{expr: src, pos: pos, d: d}}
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
			out.bodies = append(out.bodies, u.lower(b.Body, depth))
		}
		out.els = u.lower(n.Else, depth)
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
			out.d.add(kd)
		}
		out.body = u.lower(n.Body, depth)
		return []irNode{out}
	case *ast.Element:
		if p := u.c.pluginFor(n.Tag); p != nil {
			return u.lowerPlugin(n, p, depth)
		}
		if isComponentTag(n.Tag) {
			return u.lowerComponent(n, depth)
		}
		return u.lowerElement(n, depth)
	}
	return nil
}

func isComponentTag(tag string) bool {
	return tag != "" && unicode.IsUpper(rune(tag[0])) && !strings.Contains(tag, ":")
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

func (u *unit) lowerElement(el *ast.Element, depth int) []irNode {
	open := &irOpen{tag: el.Tag, void: ast.IsVoid(el.Tag)}
	classStatic := ""
	var classParts []string
	var classDeps depSet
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
			}
		case strings.HasPrefix(a.Name, "on:"):
			if !needExpr() {
				continue
			}
			event, _, _ := strings.Cut(strings.TrimPrefix(a.Name, "on:"), ".")
			ops, act, ok := u.handler(a.Value, vpos)
			if ok {
				open.handlers = append(open.handlers, &irHandler{event: event, ops: ops, act: act, pos: vpos})
			}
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
		case a.Kind == ast.AttrStatic:
			open.static += " " + a.Name + `="` + html.EscapeString(a.Value) + `"`
		case a.Kind == ast.AttrBare:
			open.static += " " + a.Name
		default:
			src, d, ok := u.expr(a.Value, vpos)
			if ok {
				open.attrs = append(open.attrs, &irAttr{name: a.Name, expr: src, pos: vpos, d: d})
			}
		}
	}
	if len(classParts) > 0 {
		args := append([]string{strconv.Quote(classStatic)}, classParts...)
		open.attrs = append([]*irAttr{{name: "class", expr: "crest.ClassList(" + strings.Join(args, ", ") + ")", pos: u.at(el.Pos), d: classDeps}}, open.attrs...)
	} else if classStatic != "" {
		open.static = ` class="` + html.EscapeString(classStatic) + `"` + open.static
	}
	out := []irNode{open}
	if open.void {
		return out
	}
	children := el.Children
	if el.Tag == "table" {
		children = wrapTableRows(children)
	}
	out = append(out, u.lower(children, depth)...)
	return append(out, irStatic{plain: "</" + el.Tag + ">", live: "</" + el.Tag + ">"})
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

func (u *unit) lowerComponent(el *ast.Element, depth int) []irNode {
	c := &irComp{typ: el.Tag, pos: u.at(el.Pos)}
	for _, a := range el.Attrs {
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
		c.fields = append(c.fields, [2]string{exportedField(a.Name), v})
	}
	c.children = u.lower(el.Children, depth)
	return []irNode{c}
}

// staticValue reports whether an attribute is a compile-time constant and
// returns its value. A {expr} built from Go literals and package-level
// consts counts as static.
func (u *unit) staticValue(a *ast.Attribute) (string, bool) {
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
func (u *unit) lowerPlugin(el *ast.Element, p plugin.ElementPlugin, depth int) []irNode {
	spec := p.Spec()
	elPos := u.at(el.Pos)
	if depth >= maxPluginDepth {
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
		as, known := specs[a.Name]
		if !known {
			u.report("W0331", plugin.SeverityError, pos, fmt.Sprintf("unknown attribute %q on <%s>; allowed: %s", a.Name, el.Tag, strings.Join(names, ", ")))
			ok = false
			continue
		}
		seen[a.Name] = true
		if v, static := u.staticValue(a); static {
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
	switch {
	case res.HTML != "":
		return []irNode{irStatic{plain: res.HTML, live: res.HTML}}
	case res.Crest != nil:
		return u.lower(res.Crest, depth+1)
	}
	for _, imp := range res.Call.Imports {
		u.imports[imp] = true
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
