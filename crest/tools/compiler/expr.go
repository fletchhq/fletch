package compiler

import (
	"bytes"
	"encoding/json"
	"fmt"
	goast "go/ast"
	"go/parser"
	"go/printer"
	"go/scanner"
	"go/token"
	"sort"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

const sigPrefix = "crestSig_"

// depSet is the set of view fields a slot reads. always means the slot
// cannot be skipped (it calls a method or uses the receiver directly).
type depSet struct {
	always bool
	fields map[string]bool
}

func (d *depSet) field(name string) {
	if d.fields == nil {
		d.fields = map[string]bool{}
	}
	d.fields[name] = true
}

func (d *depSet) add(o depSet) {
	d.always = d.always || o.always
	for f := range o.fields {
		d.field(f)
	}
}

func (d depSet) list() []string {
	out := make([]string, 0, len(d.fields))
	for f := range d.fields {
		out = append(out, f)
	}
	sort.Strings(out)
	return out
}

// replaceSignals turns `$name` into a Go identifier outside string literals.
func replaceSignals(src string) string {
	if !strings.Contains(src, "$") {
		return src
	}
	var b strings.Builder
	for i := 0; i < len(src); i++ {
		c := src[i]
		switch {
		case c == '"' || c == '\'' || c == '`':
			j := i + 1
			for j < len(src) && src[j] != c {
				if src[j] == '\\' && c != '`' {
					j++
				}
				j++
			}
			if j >= len(src) {
				j = len(src) - 1
			}
			b.WriteString(src[i : j+1])
			i = j
		case c == '$' && i+1 < len(src) && (src[i+1] == '_' || src[i+1] >= 'a' && src[i+1] <= 'z' || src[i+1] >= 'A' && src[i+1] <= 'Z'):
			b.WriteString(sigPrefix)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// errPos maps a go/parser error inside wrapped source back to the template.
func errPos(err error, at ast.Pos, skip int) (ast.Pos, string) {
	var list scanner.ErrorList
	if el, ok := err.(scanner.ErrorList); ok && len(el) > 0 {
		list = el
		e := list[0]
		p := at
		if e.Pos.Line == 1 {
			p.Col += e.Pos.Column - 1 - skip
			p.Offset += e.Pos.Column - 1 - skip
		} else {
			p.Line += e.Pos.Line - 1
			p.Col = e.Pos.Column
		}
		return p, e.Msg
	}
	return at, err.Error()
}

func (u *unit) signalID(name string, at ast.Pos) (signalField, bool) {
	for _, s := range u.typ.signals {
		if strings.EqualFold(s.field, name) {
			return s, true
		}
	}
	u.report("W0303", plugin.SeverityError, at, fmt.Sprintf("$%s is not a signal of %s; declare a Local[T] or Shared[T] field", name, u.typ.name))
	return signalField{}, false
}

// parseExpr parses a template expression with signals replaced.
func (u *unit) parseExpr(src string, at ast.Pos) (goast.Expr, *token.FileSet, bool) {
	fset := token.NewFileSet()
	e, err := parser.ParseExprFrom(fset, "", replaceSignals(src), parser.SkipObjectResolution)
	if err != nil {
		p, msg := errPos(err, at, 0)
		u.report("W0301", plugin.SeverityError, p, "invalid Go expression: "+msg)
		return nil, nil, false
	}
	return e, fset, true
}

// rewrite resolves signals and asset() in place and returns the fields the
// node reads.
func (u *unit) rewrite(root goast.Node, at ast.Pos) depSet {
	var d depSet
	var stack []goast.Node
	recv := u.typ.recv
	goast.Inspect(root, func(n goast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return true
		}
		var parent goast.Node
		if len(stack) > 0 {
			parent = stack[len(stack)-1]
		}
		stack = append(stack, n)
		switch x := n.(type) {
		case *goast.Ident:
			if name, ok := strings.CutPrefix(x.Name, sigPrefix); ok {
				if s, ok := u.signalID(name, at); ok {
					d.field(s.field)
					x.Name = recv + "." + s.field + ".Get()"
				}
				return true
			}
			if x.Name == recv {
				if sel, ok := parent.(*goast.SelectorExpr); !ok || sel.X != x {
					d.always = true
				}
			}
		case *goast.SelectorExpr:
			if id, ok := x.X.(*goast.Ident); ok && id.Name == recv {
				d.field(x.Sel.Name)
				if call, ok := parent.(*goast.CallExpr); ok && call.Fun == x {
					d.always = true
				}
			}
		case *goast.CallExpr:
			id, ok := x.Fun.(*goast.Ident)
			switch {
			case ok && id.Name == "asset":
				id.Name = "crest.AssetURL"
				x.Args = append([]goast.Expr{goast.NewIdent("ctx")}, x.Args...)
			case ok && (id.Name == "len" || id.Name == "cap"):
			default:
				d.always = true
			}
		}
		return true
	})
	return d
}

func printNode(fset *token.FileSet, n goast.Node) string {
	var b bytes.Buffer
	printer.Fprint(&b, fset, n)
	return b.String()
}

// expr compiles a template expression to Go source.
func (u *unit) expr(src string, at ast.Pos) (string, depSet, bool) {
	e, fset, ok := u.parseExpr(src, at)
	if !ok {
		return "", depSet{}, false
	}
	d := u.rewrite(e, at)
	return printNode(fset, e), d, true
}

// forClause compiles `k, v := range x` and returns it as Go source.
func (u *unit) forClause(src string, at ast.Pos) (string, depSet, bool) {
	const head = "func(){for "
	fset := token.NewFileSet()
	e, err := parser.ParseExprFrom(fset, "", head+replaceSignals(src)+" {}}", parser.SkipObjectResolution)
	if err != nil {
		p, msg := errPos(err, at, len(head))
		u.report("W0301", plugin.SeverityError, p, "invalid for clause: "+msg)
		return "", depSet{}, false
	}
	rs, ok := e.(*goast.FuncLit).Body.List[0].(*goast.RangeStmt)
	if !ok {
		u.report("W0301", plugin.SeverityError, at, "{for} needs a range clause, such as `_, t := range b.Tasks`")
		return "", depSet{}, false
	}
	d := u.rewrite(rs.X, at)
	var b strings.Builder
	if rs.Key != nil {
		b.WriteString(printNode(fset, rs.Key))
		if rs.Value != nil {
			b.WriteString(", " + printNode(fset, rs.Value))
		}
		b.WriteString(" " + rs.Tok.String() + " ")
	}
	b.WriteString("range " + printNode(fset, rs.X))
	return b.String(), d, true
}

// action is a Tier 1 server action bound at an on: site. bare is set when
// the handler names the method without calling it; input is then how its
// input argument is built, if it takes one.
type action struct {
	method    string
	args      []string
	composite []bool
	deps      depSet
	bare      bool
	input     *formBinding
}

// handler compiles an on: value: signal assignments become opcodes and at
// most one receiver method call becomes a server action.
func (u *unit) handler(src string, at ast.Pos) (ops string, act *action, ok bool) {
	const head = "func(){"
	fset := token.NewFileSet()
	e, err := parser.ParseExprFrom(fset, "", head+replaceSignals(src)+"}", parser.SkipObjectResolution)
	if err != nil {
		p, msg := errPos(err, at, len(head))
		u.report("W0301", plugin.SeverityError, p, "invalid handler: "+msg)
		return "", nil, false
	}
	var code []any
	for _, st := range e.(*goast.FuncLit).Body.List {
		switch st := st.(type) {
		case *goast.AssignStmt:
			id, isIdent := st.Lhs[0].(*goast.Ident)
			name, isSig := "", false
			if isIdent {
				name, isSig = strings.CutPrefix(id.Name, sigPrefix)
			}
			if len(st.Lhs) != 1 || len(st.Rhs) != 1 || st.Tok != token.ASSIGN || !isSig {
				u.report("W0304", plugin.SeverityError, at, "a handler may only assign signals ($name = expr)")
				return "", nil, false
			}
			s, found := u.signalID(name, at)
			if !found {
				return "", nil, false
			}
			if !u.ops(st.Rhs[0], at, &code) {
				u.report("W0305", plugin.SeverityError, at, "signal ops support literals, signals, .field, !, &&, ||, and comparisons")
				return "", nil, false
			}
			code = append(code, []any{"s", s.id})
		case *goast.ExprStmt:
			if act != nil {
				u.report("W0304", plugin.SeverityError, at, "a handler may call at most one server action")
				return "", nil, false
			}
			if act = u.actionCall(st.X, fset, at); act == nil {
				return "", nil, false
			}
		default:
			u.report("W0304", plugin.SeverityError, at, "unsupported statement in handler")
			return "", nil, false
		}
	}
	if len(code) > 0 {
		b, _ := json.Marshal(code)
		ops = string(b)
	}
	return ops, act, true
}

func (u *unit) actionCall(x goast.Expr, fset *token.FileSet, at ast.Pos) *action {
	fun := x
	var args []goast.Expr
	call, isCall := x.(*goast.CallExpr)
	if isCall {
		fun, args = call.Fun, call.Args
	}
	sel, ok := fun.(*goast.SelectorExpr)
	var id *goast.Ident
	if ok {
		id, ok = sel.X.(*goast.Ident)
	}
	if !ok || id.Name != u.typ.recv {
		u.report("W0304", plugin.SeverityError, at, "a server action must be a method of "+u.typ.recv+", such as "+u.typ.recv+".Save or "+u.typ.recv+".Toggle(Input{...})")
		return nil
	}
	a := &action{method: sel.Sel.Name, bare: !isCall}
	for _, arg := range args {
		_, lit := arg.(*goast.CompositeLit)
		a.deps.add(u.rewrite(arg, at))
		a.args = append(a.args, printNode(fset, arg))
		a.composite = append(a.composite, lit)
	}
	return a
}

// ops compiles a signal expression to stack opcodes for the client runtime.
func (u *unit) ops(e goast.Expr, at ast.Pos, out *[]any) bool {
	switch x := e.(type) {
	case *goast.ParenExpr:
		return u.ops(x.X, at, out)
	case *goast.BasicLit:
		var v any
		switch x.Kind {
		case token.STRING:
			s, err := strconv.Unquote(x.Value)
			if err != nil {
				return false
			}
			v = s
		case token.INT, token.FLOAT:
			f, err := strconv.ParseFloat(x.Value, 64)
			if err != nil {
				return false
			}
			v = f
		default:
			return false
		}
		*out = append(*out, []any{"c", v})
	case *goast.Ident:
		switch x.Name {
		case "true", "false":
			*out = append(*out, []any{"c", x.Name == "true"})
		case "nil":
			*out = append(*out, []any{"c", nil})
		default:
			name, ok := strings.CutPrefix(x.Name, sigPrefix)
			if !ok {
				return false
			}
			s, found := u.signalID(name, at)
			if !found {
				return false
			}
			*out = append(*out, []any{"g", s.id})
		}
	case *goast.SelectorExpr:
		if !u.ops(x.X, at, out) {
			return false
		}
		*out = append(*out, []any{".", x.Sel.Name})
	case *goast.UnaryExpr:
		if x.Op != token.NOT || !u.ops(x.X, at, out) {
			return false
		}
		*out = append(*out, []any{"!"})
	case *goast.BinaryExpr:
		switch x.Op {
		case token.LAND, token.LOR, token.EQL, token.NEQ, token.LSS, token.GTR, token.LEQ, token.GEQ:
		default:
			return false
		}
		if !u.ops(x.X, at, out) || !u.ops(x.Y, at, out) {
			return false
		}
		*out = append(*out, []any{x.Op.String()})
	default:
		return false
	}
	return true
}

// signalOps compiles src to opcodes when it reads only signals and
// literals, which makes it a client-side binding.
func (u *unit) signalOps(src string) (string, bool) {
	if !strings.Contains(src, "$") {
		return "", false
	}
	e, err := parser.ParseExpr(replaceSignals(src))
	if err != nil {
		return "", false
	}
	var code []any
	if !u.quietOps(e, &code) {
		return "", false
	}
	b, _ := json.Marshal(code)
	return string(b), true
}

// quietOps is ops without diagnostics, for optional client bindings.
func (u *unit) quietOps(e goast.Expr, out *[]any) bool {
	saved := u.diags
	ok := u.ops(e, ast.Pos{}, out)
	u.diags = saved
	return ok
}
