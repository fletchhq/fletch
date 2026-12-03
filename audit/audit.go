// Package audit is Fletch's audit trail contract: who did what to which
// resource, with what outcome. It has an in-memory recorder for tests and
// depends on nothing outside the standard library; durable, append-only
// storage lives in audit/postgres.
package audit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Outcome is how the audited action ended.
type Outcome string

const (
	// Success means the action completed.
	Success Outcome = "success"
	// Failure means the action was attempted and failed.
	Failure Outcome = "failure"
	// Denied means the action was refused by authorization.
	Denied Outcome = "denied"
)

// ErrInvalidEvent is wrapped by every Validate failure.
var ErrInvalidEvent = errors.New("audit: invalid event")

// Event is one audit record.
type Event struct {
	// Actor is who acted: a user ID, API key ID, or "system".
	Actor string `json:"actor"`
	// Action is what they did, such as "invoice.void". Required.
	Action string `json:"action"`
	// Resource is what it was done to, such as "invoice/inv_123".
	Resource string `json:"resource,omitempty"`
	// Outcome defaults to Success.
	Outcome   Outcome `json:"outcome"`
	RequestID string  `json:"request_id,omitempty"`
	IP        string  `json:"ip,omitempty"`
	// Time defaults to now, in UTC.
	Time time.Time `json:"time"`
	// Metadata is extra JSON-encodable detail. Keep sensitive values out.
	Metadata map[string]any `json:"metadata,omitempty"`
}

// Validate checks an event after defaults are applied.
func (e Event) Validate() error {
	if strings.TrimSpace(e.Action) == "" {
		return fmt.Errorf("%w: missing Action", ErrInvalidEvent)
	}
	switch e.Outcome {
	case Success, Failure, Denied:
	default:
		return fmt.Errorf("%w: unknown Outcome %q", ErrInvalidEvent, e.Outcome)
	}
	return nil
}

// WithDefaults returns e with Outcome and Time filled in when empty.
func (e Event) WithDefaults() Event {
	if e.Outcome == "" {
		e.Outcome = Success
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	} else {
		e.Time = e.Time.UTC()
	}
	return e
}

// Recorder stores audit events. Implementations apply WithDefaults, reject
// an invalid event, and must be safe for concurrent use.
type Recorder interface {
	Record(ctx context.Context, e Event) error
}

// MemoryRecorder keeps events in memory, for tests.
type MemoryRecorder struct {
	mu     sync.Mutex
	events []Event
}

var _ Recorder = (*MemoryRecorder)(nil)

// Record implements Recorder.
func (m *MemoryRecorder) Record(_ context.Context, e Event) error {
	e = e.WithDefaults()
	if err := e.Validate(); err != nil {
		return err
	}
	if e.Metadata != nil {
		cp := make(map[string]any, len(e.Metadata))
		for k, v := range e.Metadata {
			cp[k] = v
		}
		e.Metadata = cp
	}
	m.mu.Lock()
	m.events = append(m.events, e)
	m.mu.Unlock()
	return nil
}

// Events returns a copy of the recorded events, oldest first.
func (m *MemoryRecorder) Events() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]Event(nil), m.events...)
}

type ctxKey int

const (
	recorderKey ctxKey = iota
	actorKey
	requestIDKey
	ipKey
)

// WithRecorder returns a context that carries r for Record.
func WithRecorder(ctx context.Context, r Recorder) context.Context {
	return context.WithValue(ctx, recorderKey, r)
}

// FromContext returns the Recorder in ctx, or nil.
func FromContext(ctx context.Context) Recorder {
	r, _ := ctx.Value(recorderKey).(Recorder)
	return r
}

// WithActor returns a context whose Record calls default Actor to actor.
func WithActor(ctx context.Context, actor string) context.Context {
	return context.WithValue(ctx, actorKey, actor)
}

// WithRequestID returns a context whose Record calls default RequestID.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, requestIDKey, id)
}

// WithIP returns a context whose Record calls default IP.
func WithIP(ctx context.Context, ip string) context.Context {
	return context.WithValue(ctx, ipKey, ip)
}

// ErrNoRecorder is returned by Record when ctx carries no Recorder.
var ErrNoRecorder = errors.New("audit: no recorder in context")

// Record fills Actor, RequestID and IP from ctx when e leaves them empty and
// records e with the Recorder in ctx.
func Record(ctx context.Context, e Event) error {
	r := FromContext(ctx)
	if r == nil {
		return ErrNoRecorder
	}
	if e.Actor == "" {
		e.Actor, _ = ctx.Value(actorKey).(string)
	}
	if e.RequestID == "" {
		e.RequestID, _ = ctx.Value(requestIDKey).(string)
	}
	if e.IP == "" {
		e.IP, _ = ctx.Value(ipKey).(string)
	}
	return r.Record(ctx, e)
}

// Middleware returns HTTP middleware that puts rec, the client IP from
// r.RemoteAddr (so run router.TrustedProxies first behind a proxy), and the
// X-Request-Id header into the request context for Record.
func Middleware(rec Recorder) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx := WithRecorder(r.Context(), rec)
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil {
				host = r.RemoteAddr
			}
			ctx = WithIP(ctx, host)
			if id := r.Header.Get("X-Request-Id"); id != "" && len(id) <= 128 {
				ctx = WithRequestID(ctx, id)
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}
