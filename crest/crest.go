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

func (f ComponentFunc) Render(ctx context.Context, w io.Writer) error { return f(ctx, w) }

// AssetResolver maps a logical asset name to the URL the page should use.
type AssetResolver interface {
	AssetURL(logical string) string
}

// AssetResolverFunc adapts a function to AssetResolver.
type AssetResolverFunc func(logical string) string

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
	w   io.Writer
	err error
}

func NewWriter(w io.Writer) *Writer { return &Writer{w: w} }

// Raw writes trusted markup.
func (w *Writer) Raw(s string) {
	if w.err == nil {
		_, w.err = io.WriteString(w.w, s)
	}
}

// Text writes v as escaped text.
func (w *Writer) Text(v any) { w.Raw(EscapeHTML(Stringify(v))) }

// TextString writes s as escaped text without boxing it into an interface.
func (w *Writer) TextString(s string) { w.Raw(EscapeHTML(s)) }

// TextInt writes n as text.
func (w *Writer) TextInt(n int64) { w.Raw(strconv.FormatInt(n, 10)) }

// Attr writes ` name="v"`; a bool v writes ` name` or nothing. Event
// handler and unsafe URL values are neutralized as slot.SafeAttr does.
func (w *Writer) Attr(name string, v any) {
	switch x := slot.SafeAttr(name, AttrValue(v)).(type) {
	case bool:
		if x {
			w.Raw(" " + name)
		}
	case string:
		w.Raw(" " + name + `="` + EscapeHTML(x) + `"`)
	}
}

// Component renders c in place.
func (w *Writer) Component(ctx context.Context, c Component) {
	if w.err == nil && c != nil {
		w.err = c.Render(ctx, w.w)
	}
}

func (w *Writer) Err() error { return w.err }
