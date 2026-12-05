// Package slot holds the rendered-tree types that Crest-generated views
// produce and Live consumes: statics tables, slot kinds, change tracking,
// handler refs, and signal value types.
package slot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"html"
	"io"
	"strconv"
)

// SlotKind is the compile-time kind of a dynamic slot.
type SlotKind uint8

// The slot kinds.
const (
	Text SlotKind = iota
	Attr
	Block
	List
	Component
)

var kindNames = [...]string{"text", "attr", "block", "list", "component"}

func (k SlotKind) String() string {
	if int(k) < len(kindNames) {
		return kindNames[k]
	}
	return "unknown"
}

// MarshalText encodes k as its String form.
func (k SlotKind) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

// Template is the static half of a rendered scope. Statics has one more
// entry than Kinds; slot i sits between Statics[i] and Statics[i+1].
// Names holds the attribute name of each Attr slot and "" elsewhere.
type Template struct {
	Fingerprint string
	Statics     []string
	Kinds       []SlotKind
	Names       []string
}

// Handler is a server action bound at a handler-ref site.
type Handler func(ctx context.Context) error

// Rendered is one scope of a view: its template plus dynamic slot values.
//
// Dynamic values by kind: Text is a string; Attr is a string, or a bool for
// presence; Block and Component are *Rendered (nil for an empty block);
// List is *Keyed. A slot that is absent from Dynamic was skipped because none
// of its inputs were dirty. Signals and Handlers are set on the root scope
// only; handler refs are path-qualified ("h0", "2.h0", "3.k42.h1").
type Rendered struct {
	Template
	Dynamic  map[int]any
	Signals  map[int]any
	Handlers map[string]Handler
}

// Keyed is the value of a keyed comprehension slot. Every item shares the
// row Template.
type Keyed struct {
	Template
	Items []Item
}

// Item is one keyed row.
type Item struct {
	Key     string
	Dynamic map[int]any
}

// Renderer is implemented by views that Live can drive.
type Renderer interface {
	RenderSlots(t *Track) Rendered
}

// Fingerprint hashes a template's statics, kinds, names, and the
// fingerprints of nested templates.
func Fingerprint(statics []string, kinds []SlotKind, names []string, nested ...string) string {
	h := sha256.New()
	for _, part := range [][]string{statics, names, nested} {
		for _, s := range part {
			_, _ = io.WriteString(h, strconv.Itoa(len(s)))
			_, _ = io.WriteString(h, ":")
			_, _ = io.WriteString(h, s)
		}
		h.Write([]byte{0})
	}
	for _, k := range kinds {
		h.Write([]byte{byte(k)})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// OpenAnchor returns the comment that opens slot i in rendered HTML. The
// client finds text, block, and list slots and list rows by these markers.
func OpenAnchor(i int) string { return "<!--f" + strconv.Itoa(i) + "-->" }

// CloseAnchor returns the comment that closes slot i in rendered HTML.
func CloseAnchor(i int) string { return "<!--/f" + strconv.Itoa(i) + "-->" }

// Comments that delimit list rows in rendered HTML.
const (
	RowOpen  = "<!--fr-->"
	RowClose = "<!--/fr-->"
)

// WriteHTML writes the anchored HTML of r.
func WriteHTML(w io.Writer, r *Rendered) error {
	var b bytes.Buffer
	writeScope(&b, &r.Template, r.Dynamic)
	_, err := w.Write(b.Bytes())
	return err
}

func writeScope(b *bytes.Buffer, t *Template, dyn map[int]any) {
	for i, s := range t.Statics {
		b.WriteString(s)
		if i < len(t.Kinds) {
			writeValue(b, t.Kinds[i], t.Names[i], dyn[i])
		}
	}
}

func writeValue(b *bytes.Buffer, k SlotKind, name string, v any) {
	switch k {
	case Text:
		s, _ := v.(string)
		b.WriteString(html.EscapeString(s))
	case Attr:
		switch x := SafeAttr(name, v).(type) {
		case bool:
			if x {
				b.WriteString(" " + name)
			}
		case string:
			b.WriteString(" " + name + `="` + html.EscapeString(x) + `"`)
		}
	case Block, Component:
		if r, ok := v.(*Rendered); ok && r != nil {
			writeScope(b, &r.Template, r.Dynamic)
		}
	case List:
		if l, ok := v.(*Keyed); ok && l != nil {
			for _, it := range l.Items {
				b.WriteString(RowOpen)
				writeScope(b, &l.Template, it.Dynamic)
				b.WriteString(RowClose)
			}
		}
	}
}

// RenderComponent renders a child component as a Component slot value.
// prefix is the full path that qualifies the child's handler refs (the
// parent's prefix plus "3." for slot 3), so refs in the child's markup and
// in the returned Handlers are unique within the root view. A
// child that implements Renderer is rendered through RenderSlots with a
// fresh all-dirty track; any other Render-only component becomes a single
// static scope.
func RenderComponent(t *Track, prefix string, c any) *Rendered {
	if c == nil {
		return nil
	}
	if r, ok := c.(Renderer); ok {
		child := NewTrack(t.Context())
		child.prefix = prefix
		child.MarkAll()
		out := r.RenderSlots(child)
		return &out
	}
	type plain interface {
		Render(ctx context.Context, w io.Writer) error
	}
	p, ok := c.(plain)
	if !ok {
		return nil
	}
	var b bytes.Buffer
	if err := p.Render(t.Context(), &b); err != nil {
		b.Reset()
	}
	s := b.String()
	return &Rendered{Template: Template{Fingerprint: Fingerprint([]string{s}, nil, nil), Statics: []string{s}}}
}

// Fragment is markup passed into a component: its default children or a
// named slot. Crest generates one per use site, with Plain for Render and
// Live for RenderSlots, so handlers inside the fragment still reach the
// parent view.
type Fragment struct {
	Plain func(ctx context.Context, w io.Writer) error
	Live  func(t *Track) Rendered
}

// Render writes the fragment's plain HTML.
func (f Fragment) Render(ctx context.Context, w io.Writer) error { return f.Plain(ctx, w) }

// RenderSlots renders the fragment for Live with t.
func (f Fragment) RenderSlots(t *Track) Rendered { return f.Live(t) }

// SignalSource lists pointers to a view's signal fields in signal-id order.
// Crest generates it for views with pointer receivers; Live uses it to
// restore recovered signals.
type SignalSource interface {
	CrestSignals() []any
}

// SignalNamer lists the Go field names of a view's signals in signal-id
// order. Crest generates it for every view with signals; Live can write
// the names on the live root for client code that addresses a signal by
// name.
type SignalNamer interface {
	CrestSignalNames() []string
}

// Authorizer must be implemented by every server action input. Embed
// router.Public (fletch.Public) to allow any caller on purpose.
type Authorizer interface {
	Authorize(ctx context.Context) error
}

// Authorize runs in.Authorize. Generated handlers call it for every action
// argument, so an input type without Authorize fails to compile.
func Authorize(ctx context.Context, in Authorizer) error {
	return in.Authorize(ctx)
}
