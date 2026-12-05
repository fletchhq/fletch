package jsongen

// The helpers below are copied into a generated file that uses them, so
// the file needs no package of Fletch's. jsonAppendString matches
// appendString in emit.go.

var helperOrder = []string{"string", "float", "marshal", "empty", "zero"}

var helperImports = map[string][]string{
	"string":  {"unicode/utf8"},
	"float":   {"encoding/json", "math", "strconv"},
	"marshal": {"encoding/json"},
	"empty":   {"reflect"},
	"zero":    {"reflect"},
}

var helperSource = map[string]string{
	"string": `
// jsonAppendString appends s as a JSON string, escaped as encoding/json
// escapes it, with <, >, and & escaped when html is set.
func jsonAppendString(dst []byte, s string, html bool) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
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
		if r == utf8.RuneError && size == 1 {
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
`,
	"float": `
// jsonAppendFloat appends f in encoding/json's format for a float of the
// given bits, and panics with json.Marshal's error on NaN and infinities.
func jsonAppendFloat(dst []byte, f float64, bits int) []byte {
	if math.IsInf(f, 0) || math.IsNaN(f) {
		panic(&json.UnsupportedValueError{Str: strconv.FormatFloat(f, 'g', -1, bits)})
	}
	abs := math.Abs(f)
	format := byte('f')
	if abs != 0 {
		if bits == 64 && (abs < 1e-6 || abs >= 1e21) || bits == 32 && (float32(abs) < 1e-6 || float32(abs) >= 1e21) {
			format = 'e'
		}
	}
	dst = strconv.AppendFloat(dst, f, format, -1, bits)
	if format == 'e' {
		if n := len(dst); n >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}
`,
	"marshal": `
// jsonMarshal appends json.Marshal(v), and panics with its error.
func jsonMarshal(dst []byte, v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return append(dst, b...)
}
`,
	"empty": `
// jsonIsEmpty is encoding/json's omitempty test for the field at p.
func jsonIsEmpty[T any](p *T) bool {
	v := reflect.ValueOf(p).Elem()
	switch v.Kind() {
	case reflect.Array, reflect.Map, reflect.Slice, reflect.String:
		return v.Len() == 0
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Interface, reflect.Pointer:
		return v.IsZero()
	}
	return false
}
`,
	"zero": `
// jsonIsZero is encoding/json's omitzero test for the field at p: its
// IsZero method, else the zero value.
func jsonIsZero[T any](p *T) bool {
	type zeroer interface{ IsZero() bool }
	t := reflect.TypeFor[T]()
	v := reflect.ValueOf(p).Elem()
	switch {
	case t.Implements(reflect.TypeFor[zeroer]()):
		if (t.Kind() == reflect.Pointer || t.Kind() == reflect.Interface) && v.IsNil() {
			return true
		}
		return v.Interface().(zeroer).IsZero()
	case reflect.PointerTo(t).Implements(reflect.TypeFor[zeroer]()):
		return any(p).(zeroer).IsZero()
	}
	return v.IsZero()
}
`,
}
