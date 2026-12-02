package live

import (
	"context"
	"reflect"

	"github.com/fletchhq/fletch/crest/slot"
)

// Observer receives Live lifecycle events for traces and metrics. Its
// methods use only standard library types, so an implementation does not
// need to import live. Methods are called from many goroutines at once and
// must not block.
type Observer interface {
	// StartMount is called before a view's Mount, and Recover after a
	// remount. ctx is the request's context. While Mount runs, the view's
	// *Ctx looks values up in the returned context. end gets Mount's error.
	StartMount(ctx context.Context, view string) (context.Context, func(err error))
	// StartEvent is called before an action runs. event is the handler ref
	// the client sent ("h3", "1.k2.h0"), or "subscribe" for a batch of
	// subscription messages. ctx is the session's context. While the action
	// runs, the view's *Ctx looks values up in the returned context. end
	// gets the action's error.
	StartEvent(ctx context.Context, view, event string) (context.Context, func(err error))
	// SessionChanged reports a session of view that opened, attached,
	// detached, expired, or was evicted (SessionOpen and the others), with
	// how the change moved the handler's active and detached counts. The
	// moves of every handler sharing an Observer sum to their total counts.
	SessionChanged(view, change string, dActive, dDetached int)
	// SessionMemory reports a session's new memory estimate, or 0 when the
	// session ended, and how that moved the handler's total estimate.
	SessionMemory(view string, sessionBytes, dBytes int64)
}

// The changes SessionChanged reports.
const (
	// SessionOpen: a dead render or a remount created the session.
	SessionOpen = "open"
	// SessionAttach: a client connection attached.
	SessionAttach = "attach"
	// SessionDetach: the client connection went away; the session waits
	// out its grace period.
	SessionDetach = "detach"
	// SessionExpire: no client attached within the pending TTL or grace.
	SessionExpire = "expire"
	// SessionEvict: the session was closed early, to make room under
	// WithMaxSessions or WithMaxDetached, after a crash, or after its
	// subscription backlog overflowed.
	SessionEvict = "evict"
)

// WithObserver sets the Observer that sees mounts, events, and session
// changes.
func WithObserver(o Observer) Option { return func(h *Handler) { h.observer = o } }

// Stats is a snapshot of a handler's sessions.
type Stats struct {
	// Active counts sessions with a client attached or waiting for their
	// first attach.
	Active int
	// Detached counts sessions waiting for their client to come back.
	Detached int
	// MemoryBytes is the estimated memory of all sessions.
	MemoryBytes int64
	// Evictions counts SessionEvict changes since the handler was made.
	Evictions int64
}

// Stats returns the handler's current session counts and memory estimate.
func (h *Handler) Stats() Stats {
	h.mu.Lock()
	defer h.mu.Unlock()
	return Stats{
		Active:      len(h.sessions) - h.detached.Len(),
		Detached:    h.detached.Len(),
		MemoryBytes: h.memBytes,
		Evictions:   h.evictions,
	}
}

func (h *Handler) changed(s *session, change string, dActive, dDetached int) {
	if h.observer != nil {
		h.observer.SessionChanged(s.view, change, dActive, dDetached)
	}
}

// removal is what removeLocked took out of the handler's counts.
type removal struct {
	live, detached bool
	mem            int64
}

// removed reports a removal to the Observer. change is SessionExpire,
// SessionEvict, or "" for a session that never opened and so was never
// reported.
func (h *Handler) removed(s *session, change string, r removal) {
	if h.observer == nil || !r.live || change == "" {
		return
	}
	if r.detached {
		h.observer.SessionChanged(s.view, change, 0, -1)
	} else {
		h.observer.SessionChanged(s.view, change, -1, 0)
	}
	if r.mem != 0 {
		h.observer.SessionMemory(s.view, 0, -r.mem)
	}
}

type startFunc func() (context.Context, func(error))

func (h *Handler) startMount(ctx context.Context, view string) startFunc {
	if h.observer == nil {
		return nil
	}
	return func() (context.Context, func(error)) { return h.observer.StartMount(ctx, view) }
}

// observe runs fn between the Observer's start and end, with the
// Observer's context overlaid on the view's *Ctx.
func (s *session) observe(start startFunc, fn func() error) error {
	if start == nil {
		return fn()
	}
	ctx, end := start()
	s.vctx.span.Store(&spanCtx{ctx})
	err := fn()
	s.vctx.span.Store(nil)
	end(err)
	return err
}

func (s *session) observeEvent(event string, fn func() error) error {
	o := s.h.observer
	if o == nil {
		return fn()
	}
	return s.observe(func() (context.Context, func(error)) { return o.StartEvent(s.ctx, s.view, event) }, fn)
}

// updateMemory records the session's memory estimate. It runs on the
// session's goroutine, or before that goroutine starts.
func (s *session) updateMemory() {
	n := s.EstimateMemoryBytes()
	h := s.h
	h.mu.Lock()
	if h.sessions[s.id] != s {
		h.mu.Unlock()
		return
	}
	delta := n - s.mem
	h.memBytes += delta
	s.mem = n
	h.mu.Unlock()
	if h.observer != nil {
		h.observer.SessionMemory(s.view, n, delta)
	}
}

// Rough per-item costs, in bytes, for the estimate.
const (
	goroutineBytes = 8 << 10
	mapEntryBytes  = 48
	ifaceBytes     = 16
	funcBytes      = 32
)

// EstimateMemoryBytes estimates the memory the session holds: the session
// and its goroutine, the mailbox, the replay ring, the current render with
// its signals and handler refs, the encoder's sent templates, and the view
// struct itself. The view is measured shallowly: the strings, slices, and
// maps its fields hold count by length, but what they point to does not.
// It reads state the session's goroutine owns, so only that goroutine may
// call it once the session runs.
func (s *session) EstimateMemoryBytes() int64 {
	n := int64(reflect.TypeFor[session]().Size()+reflect.TypeFor[Ctx]().Size()) + goroutineBytes
	n += int64(cap(s.mail)) * ifaceBytes
	n += int64(s.ringSize) + int64(cap(s.ring))*int64(reflect.TypeFor[ringFrame]().Size())
	n += renderedBytes(&s.cur)
	for _, v := range s.cur.Signals {
		n += mapEntryBytes + valueBytes(v)
	}
	for ref := range s.cur.Handlers {
		n += mapEntryBytes + int64(len(ref)) + funcBytes
	}
	if s.enc != nil {
		for fp := range s.enc.sent {
			n += mapEntryBytes + int64(len(fp))
		}
	}
	return n + shallowBytes(reflect.ValueOf(s.comp))
}

// renderedBytes counts a render's dynamic values. Templates are shared by
// every session, so they do not count.
func renderedBytes(r *slot.Rendered) int64 {
	n := int64(reflect.TypeFor[slot.Rendered]().Size())
	for _, v := range r.Dynamic {
		n += mapEntryBytes + valueBytes(v)
	}
	return n
}

func valueBytes(v any) int64 {
	switch v := v.(type) {
	case string:
		return int64(len(v))
	case *slot.Rendered:
		if v != nil {
			return renderedBytes(v)
		}
	case *slot.Keyed:
		if v == nil {
			return 0
		}
		n := int64(reflect.TypeFor[slot.Keyed]().Size())
		for _, it := range v.Items {
			n += int64(reflect.TypeFor[slot.Item]().Size()) + int64(len(it.Key))
			for _, d := range it.Dynamic {
				n += mapEntryBytes + valueBytes(d)
			}
		}
		return n
	}
	return 0
}

// shallowBytes is the size of the view struct plus the backing storage of
// its string, slice, and map fields, and of the strings those slices and
// maps hold, without following pointers.
func shallowBytes(v reflect.Value) int64 {
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return 0
		}
		v = v.Elem()
	}
	n := int64(v.Type().Size())
	if v.Kind() != reflect.Struct {
		return n
	}
	for i := range v.NumField() {
		f := v.Field(i)
		switch f.Kind() {
		case reflect.String:
			n += int64(f.Len())
		case reflect.Slice:
			n += int64(f.Cap()) * int64(f.Type().Elem().Size())
			if f.Type().Elem().Kind() == reflect.String {
				for j := range f.Len() {
					n += int64(f.Index(j).Len())
				}
			}
		case reflect.Map:
			n += int64(f.Len()) * (int64(f.Type().Key().Size()+f.Type().Elem().Size()) + 8)
			for it := f.MapRange(); it.Next(); {
				if it.Key().Kind() == reflect.String {
					n += int64(it.Key().Len())
				}
				if it.Value().Kind() == reflect.String {
					n += int64(it.Value().Len())
				}
			}
		}
	}
	return n
}

func viewName(c Component) string {
	t := reflect.TypeOf(c)
	for t != nil && t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == nil {
		return ""
	}
	return t.String()
}
