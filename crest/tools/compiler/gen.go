package compiler

import (
	"fmt"
	"go/scanner"
	"go/token"
	"html"
	"sort"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/slot"
)

type gen struct {
	u     *unit
	tpls  []string
	nTpl  int
	nArg  int
	marks []ast.Pos
	// markExprs holds, per mark, the Go expression written right after it,
	// or "" when the mark does not precede a template expression.
	markExprs []string
	// needH is set once any handler, component, or outlet is generated,
	// so a view without them skips the handler map.
	needH bool
}

// mark tags generated code with a template position. The markers become
// source-map entries and are stripped after formatting.
func (g *gen) mark(p ast.Pos) string {
	g.marks = append(g.marks, p)
	g.markExprs = append(g.markExprs, "")
	return fmt.Sprintf("/*crest:%d*/", len(g.marks)-1)
}

// markExpr marks expr, the Go form of the template expression at p, and
// returns it with its marker. Its tokens get column-exact source-map segments.
func (g *gen) markExpr(p ast.Pos, expr string) string {
	m := g.mark(p)
	g.markExprs[len(g.markExprs)-1] = expr
	return m + expr
}

// isStatic reports whether nodes render the same markup every time.
func isStatic(nodes []irNode) bool {
	for _, n := range nodes {
		switch n := n.(type) {
		case irStatic:
		case *irOpen:
			if len(n.attrs) > 0 || len(n.handlers) > 0 || n.liveStatic != "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func staticHTML(nodes []irNode) string {
	var b strings.Builder
	for _, n := range nodes {
		switch n := n.(type) {
		case irStatic:
			b.WriteString(n.plain)
		case *irOpen:
			b.WriteString("<" + n.tag + n.static + ">")
		}
	}
	return b.String()
}

func (g *gen) plain(w *strings.Builder, nodes []irNode, cw string) {
	var pending strings.Builder
	flush := func() {
		if pending.Len() > 0 {
			fmt.Fprintf(w, "%s.Raw(%s)\n", cw, strconv.Quote(pending.String()))
			pending.Reset()
		}
	}
	for _, n := range nodes {
		switch n := n.(type) {
		case irStatic:
			pending.WriteString(n.plain)
		case *irText:
			flush()
			switch n.kind {
			case "string":
				fmt.Fprintf(w, "%s.TextString(%s)\n", cw, g.markExpr(n.pos, n.expr))
			case "int":
				fmt.Fprintf(w, "%s.TextInt(int64(%s))\n", cw, g.markExpr(n.pos, n.expr))
			default:
				fmt.Fprintf(w, "%s.Text(%s)\n", cw, g.markExpr(n.pos, n.expr))
			}
		case *irOpen:
			pending.WriteString("<" + n.tag + n.static)
			for _, a := range n.attrs {
				flush()
				method := "Attr"
				if a.optional {
					method = "OptionalAttr"
				}
				fmt.Fprintf(w, "%s.%s(%q, %s)\n", cw, method, a.name, g.markExpr(a.pos, a.expr))
			}
			pending.WriteString(">")
		case *irIf:
			flush()
			for i, c := range n.conds {
				if i > 0 {
					w.WriteString("} else ")
				}
				fmt.Fprintf(w, "if %s {\n", g.markExpr(n.pos[i], c))
				g.plain(w, n.bodies[i], cw)
			}
			if n.hasElse {
				w.WriteString("} else {\n")
				g.plain(w, n.els, cw)
			}
			w.WriteString("}\n")
		case *irFor:
			flush()
			fmt.Fprintf(w, "for %s {\n", g.markExpr(n.pos, n.clause))
			for _, v := range n.keyLocals {
				fmt.Fprintf(w, "_ = %s\n", v)
			}
			g.plain(w, n.body, cw)
			w.WriteString("}\n")
		case *irComp:
			flush()
			fmt.Fprintf(w, "%s.Component(ctx, %s)\n", cw, g.compExpr(n, nil))
		case *irOutlet:
			flush()
			fmt.Fprintf(w, "if %s%s.%s != nil {\n%s.Component(ctx, %s.%s)\n", g.mark(n.pos), g.u.typ.recv, n.field, cw, g.u.typ.recv, n.field)
			if len(n.fallback) > 0 {
				w.WriteString("} else {\n")
				g.plain(w, n.fallback, cw)
			}
			w.WriteString("}\n")
		}
	}
	flush()
}

// plainFunc returns a func literal that renders nodes as plain HTML.
func (g *gen) plainFunc(nodes []irNode) string {
	var b strings.Builder
	b.WriteString("func(ctx context.Context, crestW io.Writer) error {\n")
	if isStatic(nodes) {
		fmt.Fprintf(&b, "_, err := io.WriteString(crestW, %s)\nreturn err\n}", strconv.Quote(staticHTML(nodes)))
		return b.String()
	}
	b.WriteString("crestCW := crest.NewWriter(crestW)\n")
	g.plain(&b, nodes, "crestCW")
	b.WriteString("return crestCW.Err()\n}")
	return b.String()
}

// compExpr is the Go value of a child component. In plain Render (s nil)
// its slots are ComponentFuncs; in RenderSlots they are slot.Fragments, so
// handlers inside them reach this view.
func (g *gen) compExpr(n *irComp, s *scope) string {
	if n.expr != "" {
		return g.markExpr(n.pos, n.expr)
	}
	var b strings.Builder
	open, assign, sep, slotSep, end := "&"+n.typ+"{", ": ", ", ", ",\n", "}"
	if n.spread != "" {
		open = fmt.Sprintf("func() *%s {\ncrestS := %s(%s)\n", n.typ, n.typ, n.spread)
		assign, sep, slotSep, end = " = ", "\n", "\n", "return &crestS\n}()"
	}
	field := func(name string) string {
		if n.spread != "" {
			return "crestS." + name
		}
		return name
	}
	b.WriteString(g.mark(n.pos) + open)
	for _, f := range n.fields {
		b.WriteString(field(f[0]) + assign + f[1] + sep)
	}
	for _, sl := range n.slots {
		if s == nil {
			fmt.Fprintf(&b, "%s%screst.ComponentFunc(%s)%s", field(sl.field), assign, g.plainFunc(sl.nodes), slotSep)
			continue
		}
		fmt.Fprintf(&b, "%s%sslot.Fragment{Plain: %s,\nLive: %s}%s", field(sl.field), assign, g.plainFunc(sl.nodes), g.liveFunc(s, sl.nodes), slotSep)
	}
	b.WriteString(end)
	return b.String()
}

// liveFunc returns a func literal that renders nodes as their own scope,
// for a fragment passed into a component.
func (g *gen) liveFunc(parent *scope, nodes []irNode) string {
	c := &scope{depth: parent.depth + 1, prefixDyn: true}
	g.live(c, nodes)
	tpl, _ := g.template(c)
	var b strings.Builder
	b.WriteString("func(crestTrack *slot.Track) slot.Rendered {\n")
	if len(c.kinds) == 0 && c.hn == 0 {
		fmt.Fprintf(&b, "return slot.Rendered{Template: %s}\n}", tpl)
		return b.String()
	}
	fmt.Fprintf(&b, "ctx := crestTrack.Context()\n_ = ctx\ncrestH := map[string]slot.Handler{}\n%s := map[int]any{}\n%s := crestTrack.Prefix()\n_ = %s\n%sreturn slot.Rendered{Template: %s, Dynamic: %s, Handlers: crestH}\n}",
		c.d(), c.p(), c.p(), c.code.String(), tpl, c.d())
	return b.String()
}

// scope is one statics table being built: the root, an {if} branch, a
// {for} row, or a fragment.
type scope struct {
	depth       int
	top         bool
	cur         strings.Builder
	statics     []string
	kinds       []slot.SlotKind
	names       []string
	nested      []string
	code        strings.Builder
	prefixConst string
	prefixDyn   bool
	hn          int
}

func (s *scope) push(k slot.SlotKind, name string) int {
	i := len(s.kinds)
	s.statics = append(s.statics, s.cur.String())
	s.cur.Reset()
	s.kinds = append(s.kinds, k)
	s.names = append(s.names, name)
	return i
}

func (s *scope) d() string { return fmt.Sprintf("crestD%d", s.depth) }
func (s *scope) p() string { return fmt.Sprintf("crestP%d", s.depth) }

// guard wraps a top-level slot so it is skipped when none of its fields
// are dirty. Nested slots are evaluated whenever their parent is.
func (s *scope) guard(d depSet, body string) {
	if !s.top || d.always {
		s.code.WriteString(body)
		return
	}
	var q []string
	for _, f := range d.list() {
		q = append(q, strconv.Quote(f))
	}
	fmt.Fprintf(&s.code, "if crestTrack.Dirty(%s) {\n%s}\n", strings.Join(q, ", "), body)
}

func (g *gen) child(s *scope, prefix string, dyn bool) *scope {
	return &scope{depth: s.depth + 1, prefixConst: s.prefixConst + prefix, prefixDyn: dyn}
}

var kindIdent = map[slot.SlotKind]string{
	slot.Text: "slot.Text", slot.Attr: "slot.Attr", slot.Block: "slot.Block", slot.List: "slot.List", slot.Component: "slot.Component",
}

func (g *gen) template(s *scope) (string, string) {
	s.statics = append(s.statics, s.cur.String())
	s.cur.Reset()
	fp := slot.Fingerprint(s.statics, s.kinds, s.names, s.nested...)
	name := fmt.Sprintf("crestTpl%s%d", g.u.typ.name, g.nTpl)
	g.nTpl++
	var b strings.Builder
	fmt.Fprintf(&b, "var %s = slot.Template{\nFingerprint: %q,\nStatics: []string{\n", name, fp)
	for _, st := range s.statics {
		b.WriteString(strconv.Quote(st) + ",\n")
	}
	b.WriteString("},\nKinds: []slot.SlotKind{")
	for i, k := range s.kinds {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(kindIdent[k])
	}
	b.WriteString("},\nNames: []string{")
	for i, n := range s.names {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(strconv.Quote(n))
	}
	b.WriteString("},\n}\n")
	g.tpls = append(g.tpls, b.String())
	return name, fp
}

// componentSlot writes a Component slot whose value is expr rendered with
// handler refs qualified by this slot's path.
func (g *gen) componentSlot(s *scope, i int, expr string) string {
	g.needH = true
	return fmt.Sprintf("{\ncrestC := slot.RenderComponent(crestTrack, %s+%q, %s)\nif crestC != nil {\nfor k, v := range crestC.Handlers {\ncrestH[k] = v\n}\ncrestC.Handlers = nil\n}\n%s[%d] = crestC\n}\n",
		s.p(), strconv.Itoa(i)+".", expr, s.d(), i)
}

func (g *gen) live(s *scope, nodes []irNode) {
	for _, n := range nodes {
		switch n := n.(type) {
		case irStatic:
			s.cur.WriteString(n.live)
		case *irText:
			i := len(s.kinds)
			if n.value {
				s.push(slot.Text, "")
			} else {
				s.cur.WriteString(slot.OpenAnchor(i))
				s.push(slot.Text, "")
				s.cur.WriteString(slot.CloseAnchor(i))
			}
			var val string
			switch n.kind {
			case "string":
				val = g.markExpr(n.pos, n.expr)
			case "int":
				g.u.imports["strconv"] = ""
				val = "strconv.FormatInt(int64(" + g.markExpr(n.pos, n.expr) + "), 10)"
			default:
				val = "crest.Stringify(" + g.markExpr(n.pos, n.expr) + ")"
			}
			s.guard(n.d, fmt.Sprintf("%s[%d] = %s\n", s.d(), i, val))
		case *irOpen:
			g.liveOpen(s, n)
		case *irIf:
			i := len(s.kinds)
			s.cur.WriteString(slot.OpenAnchor(i))
			s.push(slot.Block, "")
			s.cur.WriteString(slot.CloseAnchor(i))
			var b strings.Builder
			fmt.Fprintf(&b, "%s[%d] = nil\n", s.d(), i)
			for j, cond := range n.conds {
				if j > 0 {
					b.WriteString("} else ")
				}
				fmt.Fprintf(&b, "if %s {\n", g.markExpr(n.pos[j], cond))
				g.branch(&b, s, i, n.bodies[j])
			}
			if n.hasElse {
				b.WriteString("} else {\n")
				g.branch(&b, s, i, n.els)
			}
			b.WriteString("}\n")
			s.guard(n.deps(), b.String())
		case *irFor:
			i := len(s.kinds)
			s.cur.WriteString(slot.OpenAnchor(i))
			s.push(slot.List, "")
			s.cur.WriteString(slot.CloseAnchor(i))
			c := g.child(s, "", true)
			g.live(c, n.body)
			tpl, fp := g.template(c)
			s.nested = append(s.nested, fp)
			l, k, ix := fmt.Sprintf("crestL%d", c.depth), fmt.Sprintf("crestK%d", c.depth), fmt.Sprintf("crestI%d", c.depth)
			var b strings.Builder
			fmt.Fprintf(&b, "{\n%s := &slot.Keyed{Template: %s}\n", l, tpl)
			key := "crest.Stringify(" + n.key + ")"
			if n.key == "" {
				fmt.Fprintf(&b, "%s := 0\n", ix)
				key = "crest.Stringify(" + ix + ")"
			}
			fmt.Fprintf(&b, "for %s {\n%s := %s\n", g.markExpr(n.pos, n.clause), k, key)
			if n.key == "" {
				fmt.Fprintf(&b, "%s++\n", ix)
			}
			if len(c.kinds) == 0 && c.hn == 0 {
				fmt.Fprintf(&b, "%s.Items = append(%s.Items, slot.Item{Key: %s})\n}\n%s[%d] = %s\n}\n", l, l, k, s.d(), i, l)
			} else {
				fmt.Fprintf(&b, "%s := %s + %q + %s + \".\"\n_ = %s\n%s := map[int]any{}\n%s%s.Items = append(%s.Items, slot.Item{Key: %s, Dynamic: %s})\n}\n%s[%d] = %s\n}\n",
					c.p(), s.p(), strconv.Itoa(i)+".k", k, c.p(), c.d(), c.code.String(), l, l, k, c.d(), s.d(), i, l)
			}
			s.guard(n.deps(), b.String())
		case *irComp:
			i := len(s.kinds)
			s.cur.WriteString(slot.OpenAnchor(i))
			s.push(slot.Component, "")
			s.cur.WriteString(slot.CloseAnchor(i))
			s.guard(n.deps(), g.componentSlot(s, i, g.compExpr(n, s)))
		case *irOutlet:
			i := len(s.kinds)
			s.cur.WriteString(slot.OpenAnchor(i))
			s.push(slot.Component, "")
			s.cur.WriteString(slot.CloseAnchor(i))
			field := g.u.typ.recv + "." + n.field
			var b strings.Builder
			fmt.Fprintf(&b, "if %s%s != nil {\n%s", g.mark(n.pos), field, g.componentSlot(s, i, field))
			b.WriteString("} else {\n")
			g.branch(&b, s, i, n.fallback)
			b.WriteString("}\n")
			s.guard(n.deps(), b.String())
		}
	}
}

// branch writes the code that renders body as the nested scope in slot i
// of s: an {if} branch or a <slot> fallback.
func (g *gen) branch(b *strings.Builder, s *scope, i int, body []irNode) {
	c := g.child(s, strconv.Itoa(i)+".", s.prefixDyn)
	g.live(c, body)
	tpl, fp := g.template(c)
	s.nested = append(s.nested, fp)
	if len(c.kinds) == 0 && c.hn == 0 {
		fmt.Fprintf(b, "%s[%d] = &slot.Rendered{Template: %s}\n", s.d(), i, tpl)
		return
	}
	fmt.Fprintf(b, "%s := map[int]any{}\n%s := %s + %q\n_ = %s\n%s%s[%d] = &slot.Rendered{Template: %s, Dynamic: %s}\n",
		c.d(), c.p(), s.p(), strconv.Itoa(i)+".", c.p(), c.code.String(), s.d(), i, tpl, c.d())
}

func (g *gen) liveOpen(s *scope, n *irOpen) {
	s.cur.WriteString("<" + n.tag + n.static + n.liveStatic)
	attrs := append([]*irAttr(nil), n.attrs...)
	for _, h := range n.handlers {
		if h.ops != "" {
			s.cur.WriteString(" data-f-" + h.event + `-op="` + html.EscapeString(h.ops) + `"`)
		}
		if len(h.mods) > 0 {
			s.cur.WriteString(" data-f-" + h.event + `-mod="` + strings.Join(h.mods, " ") + `"`)
		}
		if h.act == nil {
			continue
		}
		ref := "h" + strconv.Itoa(s.hn)
		s.hn++
		g.handlerCode(s, ref, h)
		if s.prefixDyn {
			attrs = append(attrs, &irAttr{name: "data-f-" + h.event, expr: s.p() + " + " + strconv.Quote(ref)})
		} else {
			s.cur.WriteString(" data-f-" + h.event + `="` + s.prefixConst + ref + `"`)
		}
	}
	if len(attrs) > 0 || n.value {
		var marker []string
		for k, a := range attrs {
			marker = append(marker, strconv.Itoa(len(s.kinds)+k)+":"+a.name)
		}
		if n.value {
			marker = append(marker, strconv.Itoa(len(s.kinds)+len(attrs))+":value")
		}
		s.cur.WriteString(` data-fa="` + strings.Join(marker, " ") + `"`)
	}
	for _, a := range attrs {
		i := s.push(slot.Attr, a.name)
		val := a.expr
		if a.pos.Line > 0 {
			val = g.markExpr(a.pos, a.expr)
		}
		switch {
		case a.optional:
			val = fmt.Sprintf("crest.OptionalAttrValue(%q, %s)", a.name, val)
		case isARIA(a.name):
			val = fmt.Sprintf("crest.NamedAttrValue(%q, %s)", a.name, val)
		default:
			val = "crest.AttrValue(" + val + ")"
		}
		s.guard(a.d, fmt.Sprintf("%s[%d] = %s\n", s.d(), i, val))
	}
	s.cur.WriteString(">")
}

func (g *gen) handlerCode(s *scope, ref string, h *irHandler) {
	g.needH = true
	a := h.act
	var args, pre, auth []string
	for i, arg := range a.args {
		v := fmt.Sprintf("crestA%d", g.nArg)
		g.nArg++
		if a.composite[i] {
			arg = "&" + arg
		}
		pre = append(pre, v+" := "+arg)
		auth = append(auth, fmt.Sprintf("if err := slot.Authorize(ctx, %s); err != nil {\nreturn err\n}\n", v))
		args = append(args, v)
	}
	var body strings.Builder
	if a.input != nil {
		g.inputCode(&body, a.input)
		body.WriteString("if err := slot.Authorize(ctx, crestIn); err != nil {\nreturn err\n}\n")
		args = append(args, "crestIn")
	}
	call := g.u.typ.recv + "." + a.method + "(" + strings.Join(append([]string{"ctx"}, args...), ", ") + ")"
	s.code.WriteString("{\n")
	for _, p := range pre {
		s.code.WriteString(p + "\n")
	}
	fmt.Fprintf(&s.code, "crestH[%s+%q] = func(ctx context.Context) error {\n%s%sreturn %s\n}\n}\n", s.p(), ref, strings.Join(auth, ""), body.String(), g.markExpr(h.pos, call))
}

func (g *gen) file(nodes []irNode) string {
	u := g.u
	recv := u.typ.recv + " " + u.typ.name
	if u.typ.ptr {
		recv = u.typ.recv + " *" + u.typ.name
	}

	var render strings.Builder
	if isStatic(nodes) {
		fmt.Fprintf(&render, "_, err := io.WriteString(crestW, %s)\nreturn err\n", strconv.Quote(staticHTML(nodes)))
	} else {
		render.WriteString("crestCW := crest.NewWriter(crestW)\n")
		g.plain(&render, nodes, "crestCW")
		render.WriteString("return crestCW.Err()\n")
	}

	root := &scope{top: true, prefixDyn: true}
	g.live(root, nodes)
	rootTpl, _ := g.template(root)

	imports := []string{`"context"`, `"io"`, `"github.com/fletchhq/fletch/crest/slot"`}
	var std, extra []string
	for imp, name := range u.imports {
		spec := strconv.Quote(imp)
		if name != "" {
			spec = name + " " + spec
		}
		if strings.Contains(imp, ".") {
			extra = append(extra, spec)
		} else {
			std = append(std, spec)
		}
	}
	sort.Strings(std)
	sort.Strings(extra)
	imports = append(std, imports...)

	var b strings.Builder
	if !u.c.skipHeader {
		fmt.Fprintf(&b, "// Code generated by crest from %s. DO NOT EDIT.\n\n", baseName(u.file))
	}
	b.WriteString(receiverDoc(u) + "\n")
	fmt.Fprintf(&b, "package %s\n\nimport (\n%s\n", u.pkg.name, strings.Join(imports, "\n"))
	if len(extra) > 0 {
		b.WriteString("\n" + strings.Join(extra, "\n") + "\n")
	}
	b.WriteString(")\n\n")
	head := b.String()
	b.Reset()
	for _, t := range g.tpls {
		b.WriteString(t + "\n")
	}
	fmt.Fprintf(&b, "func (%s) Render(ctx context.Context, crestW io.Writer) error {\n%s}\n\n", recv, render.String())

	sigs := "nil"
	if len(u.typ.signals) > 0 {
		var parts []string
		for _, s := range u.typ.signals {
			parts = append(parts, fmt.Sprintf("%d: %s.%s.Get()", s.id, u.typ.recv, s.field))
		}
		sigs = "map[int]any{" + strings.Join(parts, ", ") + "}"
	}
	fmt.Fprintf(&b, "func (%s) RenderSlots(crestTrack *slot.Track) slot.Rendered {\n", recv)
	switch {
	case len(root.kinds) == 0 && !g.needH:
		fmt.Fprintf(&b, "return slot.Rendered{Template: %s, Signals: %s}\n}\n", rootTpl, sigs)
	default:
		handlers := "nil"
		if g.needH {
			b.WriteString("crestH := map[string]slot.Handler{}\n")
			handlers = "crestH"
		}
		fmt.Fprintf(&b, "ctx := crestTrack.Context()\n_ = ctx\ncrestD0 := map[int]any{}\ncrestP0 := crestTrack.Prefix()\n_ = crestP0\n%sreturn slot.Rendered{Template: %s, Dynamic: crestD0, Signals: %s, Handlers: %s}\n}\n",
			root.code.String(), rootTpl, sigs, handlers)
	}

	if u.typ.ptr && len(u.typ.signals) > 0 {
		var refs []string
		for _, s := range u.typ.signals {
			refs = append(refs, "&"+u.typ.recv+"."+s.field)
		}
		fmt.Fprintf(&b, "\nfunc (%s) CrestSignals() []any {\nreturn []any{%s}\n}\n", recv, strings.Join(refs, ", "))
	}
	if len(u.typ.signals) > 0 {
		var names []string
		for _, s := range u.typ.signals {
			names = append(names, strconv.Quote(s.field))
		}
		fmt.Fprintf(&b, "\nfunc (%s) CrestSignalNames() []string {\nreturn []string{%s}\n}\n", recv, strings.Join(names, ", "))
	}
	body := b.String()
	if usesPackage(body, "crest") {
		head = strings.Replace(head, `"github.com/fletchhq/fletch/crest/slot"`, `"github.com/fletchhq/fletch/crest"`+"\n"+`"github.com/fletchhq/fletch/crest/slot"`, 1)
	}
	return head + body
}

func isARIA(name string) bool {
	return len(name) > 5 && strings.EqualFold(name[:5], "aria-")
}

// receiverDoc says which name the template's expressions use for the view
// and why, since adding a method can otherwise change it unnoticed.
func receiverDoc(u *unit) string {
	r, t, file := u.typ.recv, u.typ.name, baseName(u.file)
	switch {
	case u.recvDirective:
		return fmt.Sprintf("// Template receiver: %s, set by {receiver %s} in %s.\n", r, r, file)
	case u.typ.recvFromMethod:
		return fmt.Sprintf("// Template receiver: %s, the receiver name of the first method of %s.\n// A type without named method receivers gets its lower-case initial.\n// Put {receiver name} at the top of %s to choose the name.\n", r, t, file)
	}
	return fmt.Sprintf("// Template receiver: %s, the lower-case initial of %s, which has no\n// methods with a named receiver; a method would lend its receiver name.\n// Put {receiver name} at the top of %s to choose the name.\n", r, t, file)
}

// usesPackage reports whether src refers to name.X outside literals and
// comments.
func usesPackage(src, name string) bool {
	var sc scanner.Scanner
	fset := token.NewFileSet()
	sc.Init(fset.AddFile("", -1, len(src)), []byte(src), nil, 0)
	prev := ""
	for {
		_, tok, lit := sc.Scan()
		if tok == token.EOF {
			return false
		}
		if tok == token.PERIOD && prev == name {
			return true
		}
		prev = ""
		if tok == token.IDENT {
			prev = lit
		}
	}
}
