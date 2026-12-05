// Package ast is the .crest syntax tree, its lexer, and its error-tolerant
// parser. It is a build-time package: only compilers and compiler plugins
// import it.
package ast

import (
	"fmt"
	"strconv"
)

// Pos is a source position. Line and Col are 1-based; Col counts bytes.
type Pos struct {
	File   string
	Offset int
	Line   int
	Col    int
}

// String formats p as file:line:col, or line:col when File is empty.
func (p Pos) String() string {
	if p.File == "" {
		return fmt.Sprintf("%d:%d", p.Line, p.Col)
	}
	return fmt.Sprintf("%s:%d:%d", p.File, p.Line, p.Col)
}

// Node is any node of a template.
type Node interface {
	Position() Pos
	node()
}

// TextNode is literal markup, copied to the output as written.
type TextNode struct {
	Pos   Pos
	Value string
}

// ExprNode is an escaped `{expr}` text slot. Src is the Go source between
// the braces and Pos is the position of its first byte.
type ExprNode struct {
	Pos Pos
	Src string
}

// Element is an HTML element, a component, or a plugin element.
type Element struct {
	Pos         Pos
	Tag         string
	Attrs       []*Attribute
	Children    []Node
	SelfClosing bool
	// Raw is set when the element's spec captured its body verbatim;
	// RawBody is then the body text and RawPos its first byte.
	Raw     bool
	RawBody string
	RawPos  Pos
}

// AttrKind says how an attribute's value was written.
type AttrKind uint8

// The ways an attribute value can be written.
const (
	AttrStatic AttrKind = iota // name="value", name='value', name=value
	AttrExpr                   // name={expr}
	AttrBare                   // name
)

// Attribute is one attribute of an element. For AttrExpr, Value is the Go
// source between the braces. Optional is set for name?={expr}, which
// leaves the attribute out when the value is false or "". Spread is set for
// {...expr} on a component; Name is then "...".
type Attribute struct {
	Pos      Pos
	Name     string
	Kind     AttrKind
	Value    string
	ValuePos Pos
	Optional bool
	Spread   bool
}

// IfNode is `{if}...{else if}...{else}...{/if}`.
type IfNode struct {
	Pos      Pos
	Branches []*IfBranch
	Else     []Node
	HasElse  bool
}

// IfBranch is the `{if}` or one `{else if}` of an IfNode.
type IfBranch struct {
	Pos     Pos
	Cond    string
	CondPos Pos
	Body    []Node
}

// ForNode is `{for clause key expr}...{/for}`. Key is "" when no key was given.
type ForNode struct {
	Pos       Pos
	Clause    string
	ClausePos Pos
	Key       string
	KeyPos    Pos
	Body      []Node
}

// Position returns where the text starts.
func (n *TextNode) Position() Pos { return n.Pos }

// Position returns where the expression starts.
func (n *ExprNode) Position() Pos { return n.Pos }

// Position returns where the element's start tag begins.
func (e *Element) Position() Pos { return e.Pos }

// Position returns where the attribute starts.
func (a *Attribute) Position() Pos { return a.Pos }

// Position returns where the if block starts.
func (n *IfNode) Position() Pos { return n.Pos }

// Position returns where the for block starts.
func (n *ForNode) Position() Pos { return n.Pos }

func (*TextNode) node()  {}
func (*ExprNode) node()  {}
func (*Element) node()   {}
func (*Attribute) node() {}
func (*IfNode) node()    {}
func (*ForNode) node()   {}

// Error is a positioned template error.
type Error struct {
	Pos Pos
	Msg string
}

func (e *Error) Error() string { return e.Pos.String() + ": " + e.Msg }

// File is a parsed template. Errors lists every problem the parser
// recovered from; Nodes is still the best tree it could build.
type File struct {
	Name   string
	Nodes  []Node
	Errors []*Error
}

// Attr returns the attribute named name, or nil.
func (e *Element) Attr(name string) *Attribute {
	for _, a := range e.Attrs {
		if a.Name == name {
			return a
		}
	}
	return nil
}

// StaticAttr returns the value of a static attribute, or "" when it is
// missing or dynamic. A bare attribute reads as "true".
func (e *Element) StaticAttr(name string) string {
	a := e.Attr(name)
	if a == nil {
		return ""
	}
	switch a.Kind {
	case AttrStatic:
		return a.Value
	case AttrBare:
		return "true"
	}
	return ""
}

// Errorf returns an error positioned at the element.
func (e *Element) Errorf(format string, args ...any) error {
	return &Error{Pos: e.Pos, Msg: fmt.Sprintf(format, args...)}
}

// Elem builds an element for a plugin result. Attribute parts become
// attributes; every other node becomes a child.
func Elem(tag string, parts ...Node) *Element {
	el := &Element{Tag: tag}
	for _, p := range parts {
		if a, ok := p.(*Attribute); ok {
			el.Attrs = append(el.Attrs, a)
			continue
		}
		el.Children = append(el.Children, p)
	}
	return el
}

// Attr builds a static attribute.
func Attr(name, value string) *Attribute {
	return &Attribute{Name: name, Kind: AttrStatic, Value: value}
}

// ExprAttr builds an `name={expr}` attribute.
func ExprAttr(name, expr string) *Attribute {
	return &Attribute{Name: name, Kind: AttrExpr, Value: expr}
}

// AssetCall is the Crest expression that resolves logical through the
// render context's asset resolver.
func AssetCall(logical string) string { return "asset(" + strconv.Quote(logical) + ")" }

// Text builds a literal markup node.
func Text(s string) *TextNode { return &TextNode{Value: s} }
