package compiler

import (
	"fmt"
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
}

// mark tags generated code with a template position. The markers become
// source-map entries and are stripped after formatting.
func (g *gen) mark(p ast.Pos) string {
	g.marks = append(g.marks, p)
	return fmt.Sprintf("/*crest:%d*/", len(g.marks)-1)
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
			fmt.Fprintf(w, "%s.Text(%s%s)\n", cw, g.mark(n.pos), n.expr)
		case *irOpen:
			pending.WriteString("<" + n.tag + n.static)
			for _, a := range n.attrs {
				flush()
				fmt.Fprintf(w, "%s.Attr(%q, %s%s)\n", cw, a.name, g.mark(a.pos), a.expr)
			}
			pending.WriteString(">")
		case *irIf:
			flush()
			for i, c := range n.conds {
				if i > 0 {
					w.WriteString("} else ")
				}
				fmt.Fprintf(w, "if %s%s {\n", g.mark(n.pos[i]), c)
				g.plain(w, n.bodies[i], cw)
			}
			if n.hasElse {
				w.WriteString("} else {\n")
				g.plain(w, n.els, cw)
			}
			w.WriteString("}\n")
		case *irFor:
			flush()
			fmt.Fprintf(w, "for %s%s {\n", g.mark(n.pos), n.clause)
			g.plain(w, n.body, cw)
			w.WriteString("}\n")
		case *irComp:
			flush()
			fmt.Fprintf(w, "%s.Component(ctx, %s)\n", cw, g.compExpr(n))
		}
	}
	flush()
}

func (g *gen) compExpr(n *irComp) string {
	if n.expr != "" {
		return g.mark(n.pos) + n.expr
	}
	var b strings.Builder
	b.WriteString(g.mark(n.pos) + "&" + n.typ + "{")
	for _, f := range n.fields {
		b.WriteString(f[0] + ": " + f[1] + ", ")
	}
	if len(n.children) > 0 {
		b.WriteString("Children: crest.ComponentFunc(func(ctx context.Context, crestW io.Writer) error {\ncrestCW := crest.NewWriter(crestW)\n")
		g.plain(&b, n.children, "crestCW")
		b.WriteString("return crestCW.Err()\n}),")
	}
	b.WriteString("}")
	return b.String()
}

// scope is one statics table being built: the root, an {if} branch, or a
// {for} row.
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

func (g *gen) live(s *scope, nodes []irNode) {
	for _, n := range nodes {
		switch n := n.(type) {
		case irStatic:
			s.cur.WriteString(n.live)
		case *irText:
			i := len(s.kinds)
			s.cur.WriteString(slot.OpenAnchor(i))
			s.push(slot.Text, "")
			s.cur.WriteString(slot.CloseAnchor(i))
			s.guard(n.d, fmt.Sprintf("%s[%d] = crest.Stringify(%s%s)\n", s.d(), i, g.mark(n.pos), n.expr))
		case *irOpen:
			g.liveOpen(s, n)
		case *irIf:
			i := len(s.kinds)
			s.cur.WriteString(slot.OpenAnchor(i))
			s.push(slot.Block, "")
			s.cur.WriteString(slot.CloseAnchor(i))
			var b strings.Builder
			fmt.Fprintf(&b, "%s[%d] = nil\n", s.d(), i)
			branch := func(body []irNode) {
				c := g.child(s, strconv.Itoa(i)+".", s.prefixDyn)
				g.live(c, body)
				tpl, fp := g.template(c)
				s.nested = append(s.nested, fp)
				fmt.Fprintf(&b, "%s := map[int]any{}\n%s := %s + %q\n_ = %s\n%s%s[%d] = &slot.Rendered{Template: %s, Dynamic: %s}\n",
					c.d(), c.p(), s.p(), strconv.Itoa(i)+".", c.p(), c.code.String(), s.d(), i, tpl, c.d())
			}
			for j, cond := range n.conds {
				if j > 0 {
					b.WriteString("} else ")
				}
				fmt.Fprintf(&b, "if %s%s {\n", g.mark(n.pos[j]), cond)
				branch(n.bodies[j])
			}
			if n.hasElse {
				b.WriteString("} else {\n")
				branch(n.els)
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
			fmt.Fprintf(&b, "for %s%s {\n%s := %s\n", g.mark(n.pos), n.clause, k, key)
			if n.key == "" {
				fmt.Fprintf(&b, "%s++\n", ix)
			}
			fmt.Fprintf(&b, "%s := %s + %q + %s + \".\"\n_ = %s\n%s := map[int]any{}\n%s%s.Items = append(%s.Items, slot.Item{Key: %s, Dynamic: %s})\n}\n%s[%d] = %s\n}\n",
				c.p(), s.p(), strconv.Itoa(i)+".k", k, c.p(), c.d(), c.code.String(), l, l, k, c.d(), s.d(), i, l)
			s.guard(n.deps(), b.String())
		case *irComp:
			i := len(s.kinds)
			s.cur.WriteString(slot.OpenAnchor(i))
			s.push(slot.Component, "")
			s.cur.WriteString(slot.CloseAnchor(i))
			body := fmt.Sprintf("{\ncrestC := slot.RenderComponent(crestTrack, %s)\nif crestC != nil {\nfor k, v := range crestC.Handlers {\ncrestH[%s+%q+k] = v\n}\ncrestC.Handlers = nil\n}\n%s[%d] = crestC\n}\n",
				g.compExpr(n), s.p(), strconv.Itoa(i)+".", s.d(), i)
			s.guard(n.deps(), body)
		}
	}
}

func (g *gen) liveOpen(s *scope, n *irOpen) {
	s.cur.WriteString("<" + n.tag + n.static + n.liveStatic)
	attrs := append([]*irAttr(nil), n.attrs...)
	for _, h := range n.handlers {
		if h.ops != "" {
			s.cur.WriteString(" data-f-" + h.event + `-op="` + html.EscapeString(h.ops) + `"`)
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
	if len(attrs) > 0 {
		var marker []string
		for k, a := range attrs {
			marker = append(marker, strconv.Itoa(len(s.kinds)+k)+":"+a.name)
		}
		s.cur.WriteString(` data-fa="` + strings.Join(marker, " ") + `"`)
	}
	for _, a := range attrs {
		i := s.push(slot.Attr, a.name)
		mark := ""
		if a.pos.Line > 0 {
			mark = g.mark(a.pos)
		}
		s.guard(a.d, fmt.Sprintf("%s[%d] = crest.AttrValue(%s%s)\n", s.d(), i, mark, a.expr))
	}
	s.cur.WriteString(">")
}

func (g *gen) handlerCode(s *scope, ref string, h *irHandler) {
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
	call := g.u.typ.recv + "." + a.method + "(" + strings.Join(append([]string{"ctx"}, args...), ", ") + ")"
	s.code.WriteString("{\n")
	for _, p := range pre {
		s.code.WriteString(p + "\n")
	}
	fmt.Fprintf(&s.code, "crestH[%s+%q] = func(ctx context.Context) error {\n%sreturn %s%s\n}\n}\n", s.p(), ref, strings.Join(auth, ""), g.mark(h.pos), call)
}

func (g *gen) file(nodes []irNode) string {
	u := g.u
	recv := u.typ.recv + " " + u.typ.name
	if u.typ.ptr {
		recv = u.typ.recv + " *" + u.typ.name
	}

	var render strings.Builder
	g.plain(&render, nodes, "crestCW")

	root := &scope{top: true}
	g.live(root, nodes)
	rootTpl, _ := g.template(root)

	imports := []string{`"context"`, `"io"`, `"github.com/fletchhq/fletch/crest"`, `"github.com/fletchhq/fletch/crest/slot"`}
	var extra []string
	for imp := range u.imports {
		extra = append(extra, strconv.Quote(imp))
	}
	sort.Strings(extra)

	var b strings.Builder
	fmt.Fprintf(&b, "// Code generated by crest from %s. DO NOT EDIT.\n\npackage %s\n\nimport (\n%s\n", baseName(u.file), u.pkg.name, strings.Join(imports, "\n"))
	if len(extra) > 0 {
		b.WriteString("\n" + strings.Join(extra, "\n") + "\n")
	}
	b.WriteString(")\n\n")
	for _, t := range g.tpls {
		b.WriteString(t + "\n")
	}
	fmt.Fprintf(&b, "func (%s) Render(ctx context.Context, crestW io.Writer) error {\ncrestCW := crest.NewWriter(crestW)\n%sreturn crestCW.Err()\n}\n\n", recv, render.String())

	sigs := "nil"
	if len(u.typ.signals) > 0 {
		var parts []string
		for _, s := range u.typ.signals {
			parts = append(parts, fmt.Sprintf("%d: %s.%s.Get()", s.id, u.typ.recv, s.field))
		}
		sigs = "map[int]any{" + strings.Join(parts, ", ") + "}"
	}
	fmt.Fprintf(&b, "func (%s) RenderSlots(crestTrack *slot.Track) slot.Rendered {\nctx := crestTrack.Context()\n_ = ctx\ncrestH := map[string]slot.Handler{}\ncrestD0 := map[int]any{}\ncrestP0 := \"\"\n_ = crestP0\n%sreturn slot.Rendered{Template: %s, Dynamic: crestD0, Signals: %s, Handlers: crestH}\n}\n",
		recv, root.code.String(), rootTpl, sigs)
	return b.String()
}
