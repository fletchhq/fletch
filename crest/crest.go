// Package crest is the runtime for Crest templates: the Component contract,
// HTML escaping, and the render-time asset URL hook.
package crest

import (
	"context"
	"fmt"
	"html"
	"io"
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest/slot"
)

// Component is anything that renders HTML. Crest-generated views implement it.
type Component interface {
	Render(ctx context.Context, w io.Writer) error
}

// ComponentFunc adapts a function to Component.
type ComponentFunc func(ctx context.Context, w io.Writer) error

// Render calls f(ctx, w).
func (f ComponentFunc) Render(ctx context.Context, w io.Writer) error { return f(ctx, w) }

// Raw returns a Component that writes b unescaped, such as markup a
// layout receives already rendered.
func Raw(b []byte) Component {
	return ComponentFunc(func(_ context.Context, w io.Writer) error {
		_, err := w.Write(b)
		return err
	})
}

// RawString is Raw for a string.
func RawString(s string) Component {
	return ComponentFunc(func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	})
}

// AssetResolver maps a logical asset name to the URL the page should use.
type AssetResolver interface {
	AssetURL(logical string) string
}

// AssetResolverFunc adapts a function to AssetResolver.
type AssetResolverFunc func(logical string) string

// AssetURL returns f(logical).
func (f AssetResolverFunc) AssetURL(logical string) string { return f(logical) }

type resolverKey struct{}

// WithAssetResolver returns a context whose asset() calls resolve through r.
func WithAssetResolver(ctx context.Context, r AssetResolver) context.Context {
	return context.WithValue(ctx, resolverKey{}, r)
}

// AssetURL resolves logical through the context's resolver. Without one, and
// for data: URIs, it returns logical unchanged.
func AssetURL(ctx context.Context, logical string) string {
	if strings.HasPrefix(logical, "data:") {
		return logical
	}
	if r, ok := ctx.Value(resolverKey{}).(AssetResolver); ok && r != nil {
		return r.AssetURL(logical)
	}
	return logical
}

// EscapeHTML escapes s for use as HTML text or a quoted attribute value.
func EscapeHTML(s string) string { return html.EscapeString(s) }

// Stringify formats a template expression value as text.
func Stringify(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case uint:
		return strconv.FormatUint(uint64(x), 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32)
	case fmt.Stringer:
		return x.String()
	case error:
		return x.Error()
	}
	return fmt.Sprint(v)
}

// AttrValue is the slot value of a dynamic attribute: a bool toggles the
// attribute's presence, anything else becomes its text.
func AttrValue(v any) any {
	if b, ok := v.(bool); ok {
		return b
	}
	return Stringify(v)
}

// isARIA reports whether name is an aria-* attribute, whose false is the
// text "false": a bare or missing aria attribute does not mean false.
func isARIA(name string) bool {
	return len(name) > 5 && strings.EqualFold(name[:5], "aria-")
}

// NamedAttrValue is AttrValue for the attribute name: an aria-* bool
// becomes "true" or "false" instead of toggling the attribute.
func NamedAttrValue(name string, v any) any {
	if b, ok := v.(bool); ok && isARIA(name) {
		return strconv.FormatBool(b)
	}
	return AttrValue(v)
}

// OptionalAttrValue is the slot value of an attr?={v} attribute: false
// (left out) when v is false or renders as "", else NamedAttrValue. It
// converts v once, so a Stringer is called once.
func OptionalAttrValue(name string, v any) any {
	if b, ok := v.(bool); ok {
		if !b {
			return false
		}
		return NamedAttrValue(name, b)
	}
	if s := Stringify(v); s != "" {
		return s
	}
	return false
}

// ClassIf returns name when on is true, else "".
func ClassIf(on bool, name string) string {
	if on {
		return name
	}
	return ""
}

// ClassList joins the non-empty parts with single spaces.
func ClassList(parts ...string) string {
	var b strings.Builder
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(p)
	}
	return b.String()
}

// Writer is the sticky-error writer that generated Render methods use.
type Writer struct {
	w       io.Writer
	err     error
	scratch [24]byte
}

// NewWriter returns a Writer that writes to w.
func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Raw writes trusted markup.
func (w *Writer) Raw(s string) {
	if w.err == nil {
		_, w.err = io.WriteString(w.w, s)
	}
}

// Text writes v as escaped text. Strings and integers skip Stringify.
func (w *Writer) Text(v any) {
	switch x := v.(type) {
	case string:
		w.TextString(x)
	case int:
		w.TextInt(int64(x))
	case int32:
		w.TextInt(int64(x))
	case int64:
		w.TextInt(x)
	default:
		w.TextString(Stringify(v))
	}
}

// TextString writes s as escaped text without boxing it into an interface.
// Text with nothing to escape is written as is; otherwise the runs between
// special characters go straight to the underlying writer.
func (w *Writer) TextString(s string) {
	last := 0
	for i := 0; i < len(s); i++ {
		var esc string
		switch s[i] {
		case '&':
			esc = "&amp;"
		case '<':
			esc = "&lt;"
		case '>':
			esc = "&gt;"
		case '"':
			esc = "&#34;"
		case '\'':
			esc = "&#39;"
		default:
			continue
		}
		if last < i {
			w.Raw(s[last:i])
		}
		w.Raw(esc)
		last = i + 1
	}
	if last < len(s) || last == 0 {
		w.Raw(s[last:])
	}
}

// TextInt writes n as text.
func (w *Writer) TextInt(n int64) {
	if w.err == nil {
		_, w.err = w.w.Write(strconv.AppendInt(w.scratch[:0], n, 10))
	}
}

// Attr writes ` name="v"`; a bool v writes ` name` or nothing, except on
// aria-* attributes, where it writes ` name="true"` or ` name="false"`.
// Event handler and unsafe URL values are neutralized as slot.SafeAttr does.
func (w *Writer) Attr(name string, v any) {
	switch x := slot.SafeAttr(name, NamedAttrValue(name, v)).(type) {
	case bool:
		if x {
			w.Raw(" " + name)
		}
	case string:
		w.Raw(" " + name + `="` + EscapeHTML(x) + `"`)
	}
}

// OptionalAttr writes v as Attr does, or nothing when v is false or "".
func (w *Writer) OptionalAttr(name string, v any) {
	x := OptionalAttrValue(name, v)
	if b, ok := x.(bool); ok && !b {
		return
	}
	w.Attr(name, x)
}

// Component renders c in place.
func (w *Writer) Component(ctx context.Context, c Component) {
	if w.err == nil && c != nil {
		w.err = c.Render(ctx, w.w)
	}
}

// Err returns the first write or render error; once set, later writes are
// skipped.
func (w *Writer) Err() error { return w.err }
