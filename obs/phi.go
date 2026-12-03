package obs

import (
	"context"
	"log/slog"
	"slices"
)

// RedactedText replaces sensitive values in logs, JSON, and spans.
const RedactedText = "[redacted]"

// Sensitive holds a value that must never reach a log, trace, or response
// by accident, such as a patient name or a card number. Logging it with
// slog, printing it with fmt, or encoding it as JSON gives "[redacted]";
// Value returns the real value to code that needs it.
type Sensitive[T any] struct{ v T }

// NewSensitive wraps v.
func NewSensitive[T any](v T) Sensitive[T] { return Sensitive[T]{v: v} }

// Value returns the wrapped value.
func (s Sensitive[T]) Value() T { return s.v }

// LogValue implements slog.LogValuer.
func (Sensitive[T]) LogValue() slog.Value { return slog.StringValue(RedactedText) }

// String implements fmt.Stringer.
func (Sensitive[T]) String() string { return RedactedText }

// GoString implements fmt.GoStringer, for %#v.
func (Sensitive[T]) GoString() string { return RedactedText }

// MarshalJSON encodes "[redacted]".
func (Sensitive[T]) MarshalJSON() ([]byte, error) { return []byte(`"` + RedactedText + `"`), nil }

// MarshalText encodes "[redacted]", for encoders that prefer text.
func (Sensitive[T]) MarshalText() ([]byte, error) { return []byte(RedactedText), nil }

// NewRedactingHandler wraps base so that every attribute value is logged as
// "[redacted]" unless its key is in allowlist. A key inside a group matches
// by its own name or its dotted path ("user.id"). Messages are kept, so
// write them as constants. Redaction is the default because a new attribute
// is far more likely to leak PHI than a new message.
func NewRedactingHandler(base slog.Handler, allowlist ...string) slog.Handler {
	return &redactingHandler{base: base, allow: slices.Clone(allowlist)}
}

type redactingHandler struct {
	base   slog.Handler
	allow  []string
	prefix string
}

func (h *redactingHandler) Enabled(ctx context.Context, l slog.Level) bool {
	return h.base.Enabled(ctx, l)
}

func (h *redactingHandler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, r.Message, r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(h.redact(h.prefix, a))
		return true
	})
	return h.base.Handle(ctx, out)
}

func (h *redactingHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	red := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		red[i] = h.redact(h.prefix, a)
	}
	return &redactingHandler{base: h.base.WithAttrs(red), allow: h.allow, prefix: h.prefix}
}

func (h *redactingHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &redactingHandler{base: h.base.WithGroup(name), allow: h.allow, prefix: h.prefix + name + "."}
}

func (h *redactingHandler) allowed(prefix, key string) bool {
	return slices.Contains(h.allow, key) || slices.Contains(h.allow, prefix+key)
}

func (h *redactingHandler) redact(prefix string, a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		attrs := v.Group()
		red := make([]slog.Attr, len(attrs))
		sub := prefix
		if a.Key != "" {
			sub = prefix + a.Key + "."
		}
		for i, g := range attrs {
			red[i] = h.redact(sub, g)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(red...)}
	}
	if h.allowed(prefix, a.Key) {
		return slog.Attr{Key: a.Key, Value: v}
	}
	return slog.String(a.Key, RedactedText)
}
