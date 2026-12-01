package ast

import "strings"

// ParseOption configures Parse.
type ParseOption func(*parseConfig)

type parseConfig struct{ isRaw func(string) bool }

// WithRawTags makes the parser capture the bodies of tags for which isRaw
// returns true verbatim into Element.RawBody.
func WithRawTags(isRaw func(tag string) bool) ParseOption {
	return func(c *parseConfig) { c.isRaw = isRaw }
}

var voidTags = map[string]bool{
	"area": true, "base": true, "br": true, "col": true, "embed": true, "hr": true, "img": true,
	"input": true, "link": true, "meta": true, "source": true, "track": true, "wbr": true,
}

// IsVoid reports whether tag is an HTML void element.
func IsVoid(tag string) bool { return voidTags[strings.ToLower(tag)] }

type frameKind uint8

const (
	rootFrame frameKind = iota
	elemFrame
	ifFrame
	forFrame
)

type frame struct {
	kind frameKind
	pos  Pos
	el   *Element
	ifn  *IfNode
	forn *ForNode
	kids *[]Node
}

type parser struct {
	lx    *Lexer
	stack []*frame
	errs  []*Error
}

// Parse parses a .crest template. It always returns a File; problems are
// listed in File.Errors.
func Parse(name string, src []byte, opts ...ParseOption) *File {
	var cfg parseConfig
	for _, o := range opts {
		o(&cfg)
	}
	f := &File{Name: name}
	p := &parser{lx: NewLexer(name, src, cfg.isRaw)}
	p.stack = []*frame{{kind: rootFrame, kids: &f.Nodes}}
	p.run()
	f.Errors = append(p.lx.Errors, p.errs...)
	return f
}

func (p *parser) top() *frame { return p.stack[len(p.stack)-1] }

func (p *parser) add(n Node) { *p.top().kids = append(*p.top().kids, n) }

func (p *parser) errorf(pos Pos, msg string) { p.errs = append(p.errs, &Error{Pos: pos, Msg: msg}) }

func (p *parser) push(f *frame) { p.stack = append(p.stack, f) }

func (p *parser) pop() { p.stack = p.stack[:len(p.stack)-1] }

// unwindTo pops element frames above the nearest frame of kind k, reporting
// each as unclosed. It returns false, popping nothing, when a different
// block frame or the root comes first.
func (p *parser) unwindTo(k frameKind, at Pos) bool {
	i := len(p.stack) - 1
	for ; i > 0 && p.stack[i].kind == elemFrame; i-- {
	}
	if p.stack[i].kind != k {
		return false
	}
	for len(p.stack)-1 > i {
		p.errorf(p.top().pos, "unclosed <"+p.top().el.Tag+"> before "+at.String())
		p.pop()
	}
	return true
}

func (p *parser) run() {
	for {
		t := p.lx.Next()
		switch t.Kind {
		case EOF:
			for len(p.stack) > 1 {
				f := p.top()
				switch f.kind {
				case elemFrame:
					p.errorf(f.pos, "unclosed <"+f.el.Tag+">")
				case ifFrame:
					p.errorf(f.pos, "unclosed {if}")
				case forFrame:
					p.errorf(f.pos, "unclosed {for}")
				}
				p.pop()
			}
			return
		case TextTok:
			if t.Value != "" {
				p.add(&TextNode{Pos: t.Pos, Value: t.Value})
			}
		case ExprTok:
			p.add(&ExprNode{Pos: t.ValuePos, Src: t.Value})
		case IfTok:
			n := &IfNode{Pos: t.Pos, Branches: []*IfBranch{{Pos: t.Pos, Cond: t.Value, CondPos: t.ValuePos}}}
			p.add(n)
			p.push(&frame{kind: ifFrame, pos: t.Pos, ifn: n, kids: &n.Branches[0].Body})
		case ElseIfTok, ElseTok:
			if !p.unwindTo(ifFrame, t.Pos) || p.top().ifn.HasElse {
				p.errorf(t.Pos, "{else} without a matching {if}")
				continue
			}
			f := p.top()
			if t.Kind == ElseTok {
				f.ifn.HasElse = true
				f.kids = &f.ifn.Else
				continue
			}
			b := &IfBranch{Pos: t.Pos, Cond: t.Value, CondPos: t.ValuePos}
			f.ifn.Branches = append(f.ifn.Branches, b)
			f.kids = &b.Body
		case EndIfTok:
			if !p.unwindTo(ifFrame, t.Pos) {
				p.errorf(t.Pos, "{/if} without a matching {if}")
				continue
			}
			p.pop()
		case ForTok:
			n := &ForNode{Pos: t.Pos, Clause: t.Value, ClausePos: t.ValuePos, Key: t.Key, KeyPos: t.KeyPos}
			p.add(n)
			p.push(&frame{kind: forFrame, pos: t.Pos, forn: n, kids: &n.Body})
		case EndForTok:
			if !p.unwindTo(forFrame, t.Pos) {
				p.errorf(t.Pos, "{/for} without a matching {for}")
				continue
			}
			p.pop()
		case OpenTok:
			el := &Element{Pos: t.Pos, Tag: t.Tag, Attrs: t.Attrs, SelfClosing: t.SelfClosing}
			p.add(el)
			if t.SelfClosing || IsVoid(t.Tag) {
				continue
			}
			p.push(&frame{kind: elemFrame, pos: t.Pos, el: el, kids: &el.Children})
		case RawTok:
			if f := p.top(); f.kind == elemFrame {
				f.el.Raw = true
				f.el.RawBody = t.Value
				f.el.RawPos = t.ValuePos
			}
		case CloseTok:
			p.closeElement(t)
		}
	}
}

func (p *parser) closeElement(t Token) {
	if IsVoid(t.Tag) {
		return
	}
	for i := len(p.stack) - 1; i > 0; i-- {
		f := p.stack[i]
		if f.kind != elemFrame {
			break
		}
		if f.el.Tag != t.Tag {
			continue
		}
		for len(p.stack)-1 > i {
			p.errorf(p.top().pos, "unclosed <"+p.top().el.Tag+">")
			p.pop()
		}
		p.pop()
		return
	}
	p.errorf(t.Pos, "unexpected </"+t.Tag+">")
}
