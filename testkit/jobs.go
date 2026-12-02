package testkit

import (
	"context"
	"testing"

	"github.com/fletchhq/fletch/quiver"
)

// Jobs runs the queue's due work on the caller's goroutine, under the
// virtual clock.
type Jobs struct {
	tb testing.TB
	q  quiver.Queue
}

// RunDue runs every job that is due now, including scheduled jobs whose
// time has come and jobs that handlers enqueue meanwhile, and returns how
// many ran. It fails the test on a backend error.
func (j *Jobs) RunDue(ctx context.Context) int {
	j.tb.Helper()
	n, err := j.q.RunDue(ctx)
	if err != nil {
		j.tb.Fatalf("testkit: running due jobs: %v", err)
	}
	return n
}
