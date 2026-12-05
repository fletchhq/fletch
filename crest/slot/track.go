package slot

import (
	"context"
	"encoding/json"
)

// Track records which view fields changed since the last render. Generated
// RenderSlots methods re-evaluate a slot only when one of the fields it
// reads is dirty. A nil Track is all-dirty.
type Track struct {
	ctx    context.Context
	all    bool
	dirty  map[string]struct{}
	prefix string
}

// NewTrack returns a Track with nothing dirty whose Context is ctx.
func NewTrack(ctx context.Context) *Track {
	return &Track{ctx: ctx, dirty: map[string]struct{}{}}
}

// Context is the render context; Background for a nil Track.
func (t *Track) Context() context.Context {
	if t == nil || t.ctx == nil {
		return context.Background()
	}
	return t.ctx
}

// Mark marks fields dirty, so slots that read them render again.
func (t *Track) Mark(fields ...string) {
	for _, f := range fields {
		t.dirty[f] = struct{}{}
	}
}

// MarkAll marks every field dirty.
func (t *Track) MarkAll() { t.all = true }

// Marked reports whether anything was marked.
func (t *Track) Marked() bool { return t.all || len(t.dirty) > 0 }

// Dirty reports whether any of fields is dirty.
func (t *Track) Dirty(fields ...string) bool {
	if t == nil || t.all {
		return true
	}
	for _, f := range fields {
		if _, ok := t.dirty[f]; ok {
			return true
		}
	}
	return false
}

// Local is a client-owned signal. Its value reaches the client at mount
// and whenever server code changes it.
type Local[T any] struct{ v T }

// Get returns the signal's value.
func (s Local[T]) Get() T { return s.v }

// Set sets the signal's value.
func (s *Local[T]) Set(v T) { s.v = v }

// Shared is a signal both sides may set.
type Shared[T any] struct{ v T }

// Get returns the signal's value.
func (s Shared[T]) Get() T { return s.v }

// Set sets the signal's value.
func (s *Shared[T]) Set(v T) { s.v = v }
func (s *Shared[T]) shared() {}

// IsShared reports whether ptr points to a Shared signal.
func IsShared(ptr any) bool {
	_, ok := ptr.(interface{ shared() })
	return ok
}

// MarshalJSON encodes the signal's value.
func (s Local[T]) MarshalJSON() ([]byte, error) { return json.Marshal(s.v) }

// UnmarshalJSON decodes the signal's value.
func (s *Local[T]) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &s.v) }

// MarshalJSON encodes the signal's value.
func (s Shared[T]) MarshalJSON() ([]byte, error) { return json.Marshal(s.v) }

// UnmarshalJSON decodes the signal's value.
func (s *Shared[T]) UnmarshalJSON(b []byte) error { return json.Unmarshal(b, &s.v) }

// Prefix is prepended to every handler ref rendered with this track. It is
// "" for a top-level view.
func (t *Track) Prefix() string {
	if t == nil {
		return ""
	}
	return t.prefix
}
