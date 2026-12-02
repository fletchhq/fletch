package quiver

import "context"

// Observer sees jobs enqueued and run, for traces and metrics. Methods are
// called from many goroutines at once and must not block.
type Observer interface {
	// StartEnqueue is called before a job of kind is stored. The returned
	// context is passed to the backend. trace is stored on the job as
	// Job.Trace and comes back to StartJob. end gets the backend's error.
	StartEnqueue(ctx context.Context, kind string) (_ context.Context, trace string, end func(err error))
	// StartJob is called before a delivery's handler runs; the handler gets
	// the returned context. end gets the handler's error, or the error a
	// panic became. A failed job is buried when job.Attempt has reached
	// job.MaxAttempts and retried otherwise.
	StartJob(ctx context.Context, job Job) (context.Context, func(err error))
}

// WithObserver sets the Observer that sees jobs enqueued and run.
func WithObserver(o Observer) Option {
	return func(c *Config) { c.Observer = o }
}
