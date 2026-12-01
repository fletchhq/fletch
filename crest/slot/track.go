package slot

import "context"

// Track records which view fields changed since the last render. Generated
// RenderSlots methods re-evaluate a slot only when one of the fields it
// reads is dirty. A nil Track is all-dirty.
type Track struct {
	ctx   context.Context
	all   bool
	dirty map[string]struct{}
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

func (t *Track) Mark(fields ...string) {
	for _, f := range fields {
		t.dirty[f] = struct{}{}
	}
}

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

func (s Local[T]) Get() T   { return s.v }
func (s *Local[T]) Set(v T) { s.v = v }

// Shared is a signal both sides may set.
type Shared[T any] struct{ v T }

func (s Shared[T]) Get() T   { return s.v }
func (s *Shared[T]) Set(v T) { s.v = v }
