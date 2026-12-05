package jsongen

import (
	"fmt"
	goast "go/ast"
	"strconv"
	"strings"
	"unicode/utf8"
)

type gen struct {
	pkg     *pkg
	b       strings.Builder
	imports map[string]bool
	helpers map[string]bool
	vars    int
}

func (g *gen) printf(format string, args ...any) { fmt.Fprintf(&g.b, format, args...) }

// method writes the AppendJSON method of the marked type name.
func (g *gen) method(name string) error {
	ts := g.pkg.types[name]
	if ts.TypeParams != nil {
		return fmt.Errorf("generic types are not supported")
	}
	if ts.Assign.IsValid() {
		return fmt.Errorf("mark the type an alias names, not the alias")
	}
	if g.pkg.methods[name]["AppendJSON"] {
		return fmt.Errorf("it already declares AppendJSON")
	}
	if g.pkg.marshalsDeep(ts.Name, 0) {
		return fmt.Errorf("it has MarshalJSON or MarshalText, which encoding/json calls instead")
	}
	g.vars = 0
	g.printf("\n// AppendJSON appends the JSON encoding of v to dst, as json.Marshal(v)\n// returns it.\nfunc (v %s) AppendJSON(dst []byte) []byte {\n", name)
	if st, _ := g.pkg.structOf(ts.Type); st != nil {
		if err := g.object(name, st); err != nil {
			return err
		}
	} else {
		ti, err := g.pkg.resolve(ts.Type)
		if err != nil {
			return err
		}
		if ti.base != bSlice && ti.base != bBytes {
			return fmt.Errorf("only struct and slice types can be marked")
		}
		if err := g.value("v", ts.Type, ti, false); err != nil {
			return err
		}
	}
	g.printf("return dst\n}\n")
	return nil
}

// object writes the members of a struct. Commas are static while every
// earlier member is certain to be written; after an optional one they
// depend on whether anything was.
func (g *gen) object(name string, st *goast.StructType) error {
	fields, err := g.pkg.fields(name, st)
	if err != nil {
		return err
	}
	g.printf("dst = append(dst, '{')\n")
	wrote, maybe := false, false
	for _, f := range fields {
		var conds []string
		expr := "v"
		for _, s := range f.path {
			expr += "." + s.name
			if s.ptr {
				conds = append(conds, expr+" != nil")
			}
		}
		ti, err := g.pkg.resolve(f.typ)
		if err != nil {
			return err
		}
		if f.omitEmpty {
			if c := g.empty(expr, ti); c != "false" {
				conds = append(conds, not(c))
			}
		}
		if f.omitZero {
			conds = append(conds, not(g.zero(expr, ti)))
		}
		optional := len(conds) > 0
		if optional {
			g.printf("if %s {\n", strings.Join(conds, " && "))
		}
		key := literal(string(appendKey(f.name)))
		switch {
		case wrote:
			g.printf("dst = append(dst, %s...)\n", literal(","+string(appendKey(f.name))))
		case maybe:
			g.printf("if dst[len(dst)-1] != '{' {\ndst = append(dst, ',')\n}\ndst = append(dst, %s...)\n", key)
		default:
			g.printf("dst = append(dst, %s...)\n", key)
		}
		if err := g.value(expr, f.typ, ti, f.quoted); err != nil {
			return fmt.Errorf("field %s: %w", f.name, err)
		}
		if optional {
			g.printf("}\n")
			maybe = true
		} else {
			wrote = true
		}
	}
	g.printf("dst = append(dst, '}')\n")
	return nil
}

// appendKey is the object key as encoding/json writes it: the name as a
// JSON string with HTML escaping, and a colon.
func appendKey(name string) []byte {
	return append(appendString(nil, name, true), ':')
}

// value writes the code that appends expr, of type t, to dst.
func (g *gen) value(expr string, t goast.Expr, ti typeInfo, quoted bool) error {
	if ti.how == hAppender {
		g.printf("dst = %s.AppendJSON(dst)\n", paren(expr))
		return nil
	}
	if ti.how == hMarshal {
		g.use("marshal")
		g.printf("dst = jsonMarshal(dst, %s)\n", expr)
		return nil
	}
	open, closeQ := "", ""
	if quoted {
		open, closeQ = "dst = append(dst, '\"')\n", "dst = append(dst, '\"')\n"
	}
	switch ti.base {
	case bBool:
		g.imports["strconv"] = true
		g.printf("%sdst = strconv.AppendBool(dst, %s)\n%s", open, conv("bool", expr, t, ti.named != ""), closeQ)
	case bInt:
		g.imports["strconv"] = true
		g.printf("%sdst = strconv.AppendInt(dst, %s, 10)\n%s", open, conv("int64", expr, t, ti.named != ""), closeQ)
	case bUint:
		g.imports["strconv"] = true
		g.printf("%sdst = strconv.AppendUint(dst, %s, 10)\n%s", open, conv("uint64", expr, t, ti.named != ""), closeQ)
	case bFloat32, bFloat64:
		g.use("float")
		bits := "64"
		if ti.base == bFloat32 {
			bits = "32"
		}
		g.printf("%sdst = jsonAppendFloat(dst, %s, %s)\n%s", open, conv("float64", expr, t, ti.named != ""), bits, closeQ)
	case bString:
		g.use("string")
		if quoted {
			g.printf("dst = jsonAppendString(dst, string(jsonAppendString(nil, %s, true)), false)\n", conv("string", expr, t, ti.named != ""))
		} else {
			g.printf("dst = jsonAppendString(dst, %s, true)\n", conv("string", expr, t, ti.named != ""))
		}
	case bBytes:
		g.imports["encoding/base64"] = true
		g.printf("if %s == nil {\ndst = append(dst, \"null\"...)\n} else {\ndst = append(dst, '\"')\ndst = base64.StdEncoding.AppendEncode(dst, []byte(%s))\ndst = append(dst, '\"')\n}\n", expr, expr)
	case bPtr:
		elem, err := g.pkg.resolve(ti.elem)
		if err != nil {
			return err
		}
		g.printf("if %s == nil {\ndst = append(dst, \"null\"...)\n} else {\n", expr)
		if err := g.value("*"+expr, ti.elem, elem, quoted); err != nil {
			return err
		}
		g.printf("}\n")
	case bSlice:
		elem, err := g.pkg.resolve(ti.elem)
		if err != nil {
			return err
		}
		g.vars++
		i, e := fmt.Sprintf("i%d", g.vars), fmt.Sprintf("e%d", g.vars)
		g.printf("if %s == nil {\ndst = append(dst, \"null\"...)\n} else {\ndst = append(dst, '[')\nfor %s := range %s {\nif %s > 0 {\ndst = append(dst, ',')\n}\n%s := %s[%s]\n", expr, i, expr, i, e, paren(expr), i)
		if err := g.value(e, ti.elem, elem, false); err != nil {
			return err
		}
		g.printf("}\ndst = append(dst, ']')\n}\n")
	default:
		g.use("marshal")
		g.printf("dst = jsonMarshal(dst, %s)\n", expr)
	}
	return nil
}

// empty is the condition under which omitempty leaves expr out, as
// encoding/json's isEmptyValue decides it.
func (g *gen) empty(expr string, ti typeInfo) string {
	switch ti.base {
	case bBool:
		return "!" + expr
	case bString, bBytes, bSlice, bMap:
		return "len(" + expr + ") == 0"
	case bInt, bUint:
		return expr + " == 0"
	case bFloat32, bFloat64:
		return expr + " == 0"
	case bPtr, bInterface:
		return expr + " == nil"
	case bStruct:
		return "false"
	}
	g.use("empty")
	return "jsonIsEmpty(&" + expr + ")"
}

// zero is the condition under which omitzero leaves expr out: its IsZero
// method, or the zero value.
func (g *gen) zero(expr string, ti typeInfo) string {
	if ti.named != "" && g.pkg.methods[ti.named]["IsZero"] {
		return expr + ".IsZero()"
	}
	if ti.named == "" || ti.how != hMarshal {
		switch ti.base {
		case bBool:
			return "!" + expr
		case bString:
			return expr + ` == ""`
		case bInt, bUint:
			return expr + " == 0"
		case bFloat32, bFloat64:
			return expr + " == 0"
		case bBytes, bSlice, bMap:
			return expr + " == nil"
		case bPtr:
			if id, ok := ti.elem.(*goast.Ident); ok && g.pkg.methods[id.Name]["IsZero"] {
				return expr + " == nil || " + expr + ".IsZero()"
			}
			return expr + " == nil"
		}
	}
	g.use("zero")
	return "jsonIsZero(&" + expr + ")"
}

func (g *gen) use(helper string) { g.helpers[helper] = true }

// literal is s as a Go string literal, raw when it can be.
func literal(s string) string {
	if !strings.Contains(s, "`") {
		return "`" + s + "`"
	}
	return strconv.Quote(s)
}

// paren wraps a dereference for use before a selector or an index.
func paren(expr string) string {
	if strings.HasPrefix(expr, "*") {
		return "(" + expr + ")"
	}
	return expr
}

// not negates a condition from empty or zero.
func not(c string) string {
	for _, op := range []string{" == nil", " == 0", ` == ""`} {
		if x, ok := strings.CutSuffix(c, op); ok && !strings.Contains(x, " ") {
			return x + " != " + strings.TrimPrefix(op, " == ")
		}
	}
	if x, ok := strings.CutPrefix(c, "!"); ok && !strings.Contains(x, " ") {
		return x
	}
	return "!(" + c + ")"
}

// conv converts expr, of type t, to the type a strconv function takes,
// unless it already has that type.
func conv(to, expr string, t goast.Expr, named bool) string {
	if id, ok := t.(*goast.Ident); ok && id.Name == to && !named {
		return expr
	}
	return to + "(" + expr + ")"
}

// appendString is the jsonAppendString helper, run at generation time for
// object keys.
func appendString(dst []byte, s string, html bool) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x80 {
			if b >= 0x20 && b != '"' && b != '\\' && (!html || b != '<' && b != '>' && b != '&') {
				i++
				continue
			}
			dst = append(dst, s[start:i]...)
			switch b {
			case '\\', '"':
				dst = append(dst, '\\', b)
			case '\b':
				dst = append(dst, '\\', 'b')
			case '\f':
				dst = append(dst, '\\', 'f')
			case '\n':
				dst = append(dst, '\\', 'n')
			case '\r':
				dst = append(dst, '\\', 'r')
			case '\t':
				dst = append(dst, '\\', 't')
			default:
				dst = append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xF])
			}
			i++
			start = i
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == 0xFFFD && size == 1 {
			dst = append(dst, s[start:i]...)
			dst = append(dst, "\uFFFD"...)
			i += size
			start = i
			continue
		}
		if r == '\u2028' || r == '\u2029' {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2', hex[r&0xF])
			i += size
			start = i
			continue
		}
		i += size
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}
