package quiver

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// Middleware wraps a handler. It sees every job of every kind.
type Middleware func(next HandlerFunc) HandlerFunc

// Observer sees jobs enqueued and run, for traces and metrics; obs.Provider
// implements it with OpenTelemetry. Methods are called from many goroutines
// at once and must not block.
type Observer interface {
	// StartEnqueue is called before a job of kind is stored. The returned
	// context is passed to the driver. trace is stored as RawJob.Trace and
	// comes back to StartJob. end gets the driver's error.
	StartEnqueue(ctx context.Context, kind string) (_ context.Context, trace string, end func(err error))
	// StartJob is called before a delivery's handler and middleware run;
	// they get the returned context. end gets the handler's error, or the
	// error a panic became.
	StartJob(ctx context.Context, job *RawJob) (context.Context, func(err error))
}

// WithObserver sets the Observer that sees jobs enqueued and run.
func WithObserver(o Observer) Option {
	return func(c *Config) { c.Observer = o }
}

// Recover turns a handler panic into a failed attempt whose error carries
// the stack trace. Without it the engine still recovers, without the stack.
func Recover() Middleware {
	return func(next HandlerFunc) HandlerFunc {
		return func(ctx context.Context, job *RawJob) (err error) {
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("quiver: handler for %s panicked: %v\n%s", job.Kind, r, debug.Stack())
				}
			}()
			return next(ctx, job)
		}
	}
}

// Logger logs each run with its kind, ID, queue, attempt, duration, and
// outcome: info on success and snooze, warn on a retried failure, error on
// a discard or the last attempt.
func Logger(l *slog.Logger) Middleware {
	if l == nil {
		l = slog.Default()
	}
	return func(next HandlerFunc) HandlerFunc {
		return func(ctx context.Context, job *RawJob) error {
			start := time.Now()
			err := next(ctx, job)
			attrs := []slog.Attr{
				slog.String("kind", job.Kind), slog.String("id", job.ID), slog.String("queue", job.Queue),
				slog.Int("attempt", job.Attempt), slog.Duration("duration", time.Since(start)),
			}
			level, msg := slog.LevelInfo, "quiver: job completed"
			switch {
			case err == nil:
			case IsSnooze(err):
				msg = "quiver: job snoozed"
			case IsDiscard(err) || job.Attempt >= job.MaxAttempts:
				level, msg = slog.LevelError, "quiver: job failed"
				attrs = append(attrs, slog.String("error", err.Error()))
			default:
				level, msg = slog.LevelWarn, "quiver: job will retry"
				attrs = append(attrs, slog.String("error", err.Error()))
			}
			l.LogAttrs(ctx, level, msg, attrs...)
			return err
		}
	}
}
