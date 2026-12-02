package compiler

import (
	"fmt"
	goast "go/ast"
	"go/parser"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/ast"
	"github.com/fletchhq/fletch/crest/plugin"
)

// formBinding is how a handler without arguments builds its action input:
// fields tagged form:"name" come from the submitted form, fields tagged
// live:"from=Path" from the view, and validate tags are checked before
// Authorize runs.
type formBinding struct {
	typ    string
	fields []formField
	names  []string
}

type formField struct {
	field string
	typ   string
	form  string
	from  string
	rules []rule
}

type rule struct {
	name string
	arg  string
}

var signalRefRE = regexp.MustCompile(`^\$[A-Za-z_][A-Za-z0-9_]*$`)

// signalRef resolves a bind: value, which must be a single signal.
func (u *unit) signalRef(src string, at ast.Pos) (signalField, bool) {
	src = strings.TrimSpace(src)
	if !signalRefRE.MatchString(src) {
		u.report("W0309", plugin.SeverityError, at, "bind: needs a single signal, such as {$draft}")
		return signalField{}, false
	}
	return u.signalID(src[1:], at)
}

var intTypes = map[string]int{"int": 64, "int8": 8, "int16": 16, "int32": 32, "int64": 64}
var uintTypes = map[string]int{"uint": 64, "uint8": 8, "uint16": 16, "uint32": 32, "uint64": 64}
var floatTypes = map[string]int{"float32": 32, "float64": 64}

// textKind reports the declared type of a text expression that is a plain
// view field: "string", "int", or "" when unknown.
func (u *unit) textKind(src string) string {
	e, err := parser.ParseExpr(strings.TrimSpace(src))
	if err != nil {
		return ""
	}
	sel, ok := e.(*goast.SelectorExpr)
	if !ok {
		return ""
	}
	id, ok := sel.X.(*goast.Ident)
	if !ok || id.Name != u.typ.recv {
		return ""
	}
	f, ok := u.typ.field(sel.Sel.Name)
	if !ok {
		return ""
	}
	if f.typ == "string" {
		return "string"
	}
	if _, ok := intTypes[f.typ]; ok {
		return "int"
	}
	return ""
}

func formType(typ string) bool {
	if typ == "string" || typ == "bool" || typ == "[]string" {
		return true
	}
	_, i := intTypes[typ]
	_, n := uintTypes[typ]
	_, f := floatTypes[typ]
	return i || n || f
}

// bindInput looks up the action method of a handler written without
// arguments. When the method takes a *T input of this package, it records
// how to build T. It returns false after reporting an error.
func (u *unit) bindInput(act *action, at ast.Pos) bool {
	params, ok := u.typ.methods[act.method]
	if !ok || len(params) <= 1 {
		return true
	}
	bad := func(msg string) bool {
		u.report("W0312", plugin.SeverityError, at, msg)
		return false
	}
	if len(params) > 2 || !strings.HasPrefix(params[1], "*") {
		return bad(fmt.Sprintf("%s.%s takes (%s); a handler without arguments binds only a *T input declared in this package", u.typ.recv, act.method, strings.Join(params, ", ")))
	}
	name := params[1][1:]
	ti := u.pkg.types[name]
	if ti == nil || !ti.isStruct {
		return bad(fmt.Sprintf("%s.%s takes *%s; a handler without arguments binds only a struct input declared in this package", u.typ.recv, act.method, name))
	}
	fb := &formBinding{typ: name}
	for _, f := range ti.fields {
		ff := formField{field: f.name, typ: f.typ}
		if v, ok := f.tag.Lookup("form"); ok && v != "-" {
			ff.form = v
		}
		if v, ok := f.tag.Lookup("live"); ok {
			from, ok := strings.CutPrefix(v, "from=")
			if !ok || from == "" {
				return bad(fmt.Sprintf("%s.%s: live tag must be from=<field path of %s>, such as live:\"from=Board.ID\"", name, f.name, u.typ.name))
			}
			ff.from = from
		}
		rules, err := parseRules(f.tag.Get("validate"), f.typ)
		if err != nil {
			return bad(fmt.Sprintf("%s.%s: %v", name, f.name, err))
		}
		ff.rules = rules
		if ff.form == "" && ff.from == "" && len(rules) == 0 {
			continue
		}
		if ff.form != "" && ff.from == "" {
			if !formType(f.typ) {
				return bad(fmt.Sprintf("%s.%s has type %s; form fields support string, bool, integers, floats, and []string", name, f.name, f.typ))
			}
			fb.names = append(fb.names, ff.form)
		}
		fb.fields = append(fb.fields, ff)
	}
	act.input = fb
	return true
}

func parseRules(tag, typ string) ([]rule, error) {
	if tag == "" {
		return nil, nil
	}
	if !formType(typ) || typ == "bool" {
		return nil, fmt.Errorf("validate is supported on strings, numbers, and []string, not %s", typ)
	}
	var out []rule
	for _, part := range strings.Split(tag, ",") {
		name, arg, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch name {
		case "required", "omitempty":
		case "min", "max":
			if _, err := strconv.ParseFloat(arg, 64); err != nil {
				return nil, fmt.Errorf("validate %s needs a number, got %q", name, arg)
			}
		case "oneof":
			if typ == "[]string" {
				return nil, fmt.Errorf("validate oneof is not supported on []string")
			}
			if strings.TrimSpace(arg) == "" {
				return nil, fmt.Errorf("validate oneof needs values")
			}
			if typ != "string" {
				for _, v := range strings.Fields(arg) {
					if _, err := strconv.ParseFloat(v, 64); err != nil {
						return nil, fmt.Errorf("validate oneof on %s needs numbers, got %q", typ, v)
					}
				}
			}
		default:
			return nil, fmt.Errorf("unknown validate rule %q; supported: required, omitempty, min, max, oneof", name)
		}
		out = append(out, rule{name: name, arg: arg})
	}
	return out, nil
}

// checkFormFields reports named controls of a <form> whose submit action
// input has no form field of that name (W0302).
func (u *unit) checkFormFields(form *ast.Element, open *irOpen) {
	var fb *formBinding
	var act *action
	for _, h := range open.handlers {
		if h.event == "submit" && h.act != nil && h.act.input != nil {
			fb, act = h.act.input, h.act
		}
	}
	if fb == nil {
		return
	}
	var walk func([]ast.Node)
	walk = func(nodes []ast.Node) {
		for _, n := range nodes {
			switch n := n.(type) {
			case *ast.Element:
				if n.Tag == "form" {
					continue
				}
				if a := n.Attr("name"); a != nil && a.Kind == ast.AttrStatic && isControl(n.Tag) && !slices.Contains(fb.names, a.Value) {
					u.unknownFormField(n, a, fb, act)
				}
				walk(n.Children)
			case *ast.IfNode:
				for _, b := range n.Branches {
					walk(b.Body)
				}
				walk(n.Else)
			case *ast.ForNode:
				walk(n.Body)
			}
		}
	}
	walk(form.Children)
}

func isControl(tag string) bool {
	return tag == "input" || tag == "select" || tag == "textarea" || tag == "button"
}

func (u *unit) unknownFormField(el *ast.Element, a *ast.Attribute, fb *formBinding, act *action) {
	known := "none"
	if len(fb.names) > 0 {
		known = strings.Join(fb.names, ", ")
	}
	pos := u.at(a.Pos)
	d := plugin.DiagnosticAt("W0302", plugin.SeverityError, pos,
		fmt.Sprintf("form field %q is not a field of %s.%s (submit handler %s.%s); known fields: %s", a.Value, u.pkg.name, fb.typ, u.typ.recv, act.method, known))
	d.Fix = &plugin.Fix{Kind: "none"}
	if best := closest(a.Value, fb.names); best != "" {
		d.Fix = &plugin.Fix{Kind: "edit", File: pos.File, Line: pos.Line, Col: pos.Col, Replace: `name="` + a.Value + `"`, With: `name="` + best + `"`}
	}
	u.diags = append(u.diags, d)
}

// closest returns the candidate with the smallest edit distance to s.
func closest(s string, candidates []string) string {
	best, bestD := "", -1
	for _, c := range candidates {
		if d := editDistance(s, c); bestD < 0 || d < bestD {
			best, bestD = c, d
		}
	}
	return best
}

func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// inputCode writes the statements that build the action input into
// crestIn from the form, the view, and its validate tags.
func (g *gen) inputCode(b *strings.Builder, fb *formBinding) {
	u := g.u
	fmt.Fprintf(b, "crestIn := &%s{}\n", fb.typ)
	if len(fb.names) > 0 {
		b.WriteString("crestF := slot.Form(ctx)\n")
	}
	for _, f := range fb.fields {
		dst := "crestIn." + f.field
		switch {
		case f.from != "":
			fmt.Fprintf(b, "%s = %s.%s\n", dst, u.typ.recv, f.from)
		case f.form != "":
			g.formValue(b, dst, f)
		}
	}
	for _, f := range fb.fields {
		g.validateCode(b, "crestIn."+f.field, f)
	}
}

func fieldErr(name, msg string) string {
	return fmt.Sprintf("return &slot.FieldError{Field: %q, Msg: %q}\n", name, msg)
}

func (g *gen) formValue(b *strings.Builder, dst string, f formField) {
	key := strconv.Quote(f.form)
	switch {
	case f.typ == "string":
		fmt.Fprintf(b, "%s = crestF.Get(%s)\n", dst, key)
	case f.typ == "[]string":
		fmt.Fprintf(b, "%s = crestF[%s]\n", dst, key)
	case f.typ == "bool":
		fmt.Fprintf(b, "if v := crestF.Get(%s); v != \"\" && v != \"false\" && v != \"off\" && v != \"0\" {\n%s = true\n}\n", key, dst)
	default:
		g.u.imports["strconv"] = true
		parse, msg := "", ""
		if bits, ok := intTypes[f.typ]; ok {
			parse, msg = fmt.Sprintf("strconv.ParseInt(v, 10, %d)", bits), "must be an integer"
		} else if bits, ok := uintTypes[f.typ]; ok {
			parse, msg = fmt.Sprintf("strconv.ParseUint(v, 10, %d)", bits), "must be a non-negative integer"
		} else {
			parse, msg = fmt.Sprintf("strconv.ParseFloat(v, %d)", floatTypes[f.typ]), "must be a number"
		}
		fmt.Fprintf(b, "if v := crestF.Get(%s); v != \"\" {\nn, err := %s\nif err != nil {\n%s}\n%s = %s(n)\n}\n", key, parse, fieldErr(f.form, msg), dst, f.typ)
	}
}

func (g *gen) validateCode(b *strings.Builder, x string, f formField) {
	if len(f.rules) == 0 {
		return
	}
	name := f.form
	if name == "" {
		name = f.field
	}
	str, slice := f.typ == "string", f.typ == "[]string"
	size, zero := x, x+" == 0"
	switch {
	case str:
		size, zero = "utf8.RuneCountInString("+x+")", x+` == ""`
	case slice:
		size, zero = "len("+x+")", "len("+x+") == 0"
	}
	unit := ""
	if str {
		unit = " characters"
	} else if slice {
		unit = " values"
	}
	var checks strings.Builder
	omit := false
	for _, r := range f.rules {
		if str && (r.name == "min" || r.name == "max") {
			g.u.imports["unicode/utf8"] = true
		}
		switch r.name {
		case "omitempty":
			omit = true
		case "required":
			fmt.Fprintf(b, "if %s {\n%s}\n", zero, fieldErr(name, "is required"))
		case "min":
			fmt.Fprintf(&checks, "if %s < %s {\n%s}\n", size, r.arg, fieldErr(name, "must be at least "+r.arg+unit))
		case "max":
			fmt.Fprintf(&checks, "if %s > %s {\n%s}\n", size, r.arg, fieldErr(name, "must be at most "+r.arg+unit))
		case "oneof":
			vals := strings.Fields(r.arg)
			var cmp []string
			for _, v := range vals {
				lit := v
				if str {
					lit = strconv.Quote(v)
				}
				cmp = append(cmp, x+" == "+lit)
			}
			fmt.Fprintf(&checks, "if !(%s) {\n%s}\n", strings.Join(cmp, " || "), fieldErr(name, "must be one of "+strings.Join(vals, ", ")))
		}
	}
	if checks.Len() == 0 {
		return
	}
	if omit {
		fmt.Fprintf(b, "if !(%s) {\n%s}\n", zero, checks.String())
		return
	}
	b.WriteString(checks.String())
}
