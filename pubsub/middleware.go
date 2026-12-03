package pubsub

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"
)

// Middleware wraps a handler.
type Middleware func(next Handler) Handler

// Chain wraps fn in mw; the first middleware is outermost.
func Chain(fn Handler, mw ...Middleware) Handler {
	for i := len(mw) - 1; i >= 0; i-- {
		fn = mw[i](fn)
	}
	return fn
}

// Recover turns a handler panic into an error carrying the stack trace, so
// the delivery goroutine survives and a consumer group redelivers.
func Recover() Middleware {
	return func(next Handler) Handler {
		return func(ctx context.Context, msg *RawMessage) (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("pubsub: handler for %q panicked: %v\n%s", msg.Topic, r, debug.Stack())
				}
			}()
			return next(ctx, msg)
		}
	}
}

// Logger logs each delivery with its topic, ID, group, duration, and
// error: debug on success, error on failure.
func Logger(l *slog.Logger) Middleware {
	if l == nil {
		l = slog.Default()
	}
	return func(next Handler) Handler {
		return func(ctx context.Context, msg *RawMessage) error {
			start := time.Now()
			err := next(ctx, msg)
			attrs := []slog.Attr{
				slog.String("topic", msg.Topic), slog.String("id", msg.ID),
				slog.String("group", msg.Group), slog.Duration("duration", time.Since(start)),
			}
			if err != nil {
				l.LogAttrs(ctx, slog.LevelError, "pubsub: handler failed", append(attrs, slog.String("error", err.Error()))...)
			} else {
				l.LogAttrs(ctx, slog.LevelDebug, "pubsub: message handled", attrs...)
			}
			return err
		}
	}
}

type traceKey struct{}

// ContextWithTrace returns ctx carrying the trace context string that
// Publish records on messages and handlers receive.
func ContextWithTrace(ctx context.Context, trace string) context.Context {
	return context.WithValue(ctx, traceKey{}, trace)
}

// TraceFromContext returns the trace context set by ContextWithTrace.
func TraceFromContext(ctx context.Context) string {
	s, _ := ctx.Value(traceKey{}).(string)
	return s
}

func withTraceContext(fn Handler) Handler {
	return func(ctx context.Context, msg *RawMessage) error {
		if msg.Trace != "" && TraceFromContext(ctx) == "" {
			ctx = ContextWithTrace(ctx, msg.Trace)
		}
		return fn(ctx, msg)
	}
}

type decodeReporterKey struct{}

func withDecodeReporter(ctx context.Context, fn func(*RawMessage, error)) context.Context {
	return context.WithValue(ctx, decodeReporterKey{}, fn)
}

func reportDecodeError(ctx context.Context, msg *RawMessage, err error) {
	if fn, ok := ctx.Value(decodeReporterKey{}).(func(*RawMessage, error)); ok {
		fn(msg, err)
	}
}

func logDecodeError(ctx context.Context, msg *RawMessage, err error) {
	slog.Default().LogAttrs(ctx, slog.LevelError, "pubsub: message dropped: payload does not decode",
		slog.String("topic", msg.Topic), slog.String("id", msg.ID), slog.String("group", msg.Group), slog.String("error", err.Error()))
}

// ValidatePattern reports whether pattern is a valid subscription
// pattern: '.'-separated segments, where '*' is a whole segment and '>' is
// a whole last segment.
func ValidatePattern(pattern string) error {
	if pattern == "" {
		return errors.New("pubsub: empty pattern")
	}
	segs := strings.Split(pattern, ".")
	for i, s := range segs {
		if s == ">" && i != len(segs)-1 {
			return fmt.Errorf("pubsub: pattern %q: '>' must be the last segment", pattern)
		}
		if s != "*" && s != ">" && strings.ContainsAny(s, "*>") {
			return fmt.Errorf("pubsub: pattern %q: wildcards must be whole segments", pattern)
		}
	}
	return nil
}

// MatchPattern reports whether topic matches pattern. Both are split on
// '.'; '*' matches exactly one segment and a last '>' matches one or more
// remaining segments. Every broker matches patterns this way.
func MatchPattern(pattern, topic string) bool {
	ps, ts := strings.Split(pattern, "."), strings.Split(topic, ".")
	for i, p := range ps {
		if p == ">" && i == len(ps)-1 {
			return len(ts) > i
		}
		if i >= len(ts) || p != "*" && p != ts[i] {
			return false
		}
	}
	return len(ps) == len(ts)
}
