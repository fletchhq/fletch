package quiver_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

type traceKey struct{}

type jobObserver struct {
	mu     sync.Mutex
	events []string
}

func (o *jobObserver) add(s string) {
	o.mu.Lock()
	o.events = append(o.events, s)
	o.mu.Unlock()
}

func (o *jobObserver) StartEnqueue(ctx context.Context, kind string) (context.Context, string, func(error)) {
	parent, _ := ctx.Value(traceKey{}).(string)
	return context.WithValue(ctx, traceKey{}, "enqueue"), parent + "/" + kind, func(err error) {
		o.add(fmt.Sprintf("enqueue %s err=%v", kind, err))
	}
}

func (o *jobObserver) StartJob(ctx context.Context, j *quiver.RawJob) (context.Context, func(error)) {
	return context.WithValue(ctx, traceKey{}, "job "+j.Trace), func(err error) {
		o.add(fmt.Sprintf("job %s trace=%s attempt=%d/%d err=%v", j.Kind, j.Trace, j.Attempt, j.MaxAttempts, err))
	}
}

type emailArgs struct{ To string }

func (emailArgs) Kind() string { return "email" }

func TestObserverSeesEnqueueAndRuns(t *testing.T) {
	o := &jobObserver{}
	now := time.Date(2026, 3, 4, 10, 0, 0, 0, time.UTC)
	q := quiver.Memory(quiver.WithObserver(o), quiver.WithClock(func() time.Time { return now }),
		quiver.WithBackoff(func(int) time.Duration { return 0 }))

	var handlerSaw []string
	fail := true
	quiver.Handle(q, func(ctx context.Context, j *quiver.Job[emailArgs]) error {
		a := j.Args
		v, _ := ctx.Value(traceKey{}).(string)
		handlerSaw = append(handlerSaw, v)
		if a.To == "panic" {
			panic("smtp down")
		}
		if fail {
			fail = false
			return errors.New("try again")
		}
		return nil
	})

	ctx := context.WithValue(context.Background(), traceKey{}, "req")
	if _, err := quiver.Enqueue(ctx, q, emailArgs{To: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := quiver.Enqueue(ctx, q, emailArgs{To: "panic"}, quiver.MaxAttempts(1)); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := q.RunDue(context.Background()); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}

	o.mu.Lock()
	events := slices.Clone(o.events)
	o.mu.Unlock()
	want := []string{
		"enqueue email err=<nil>",
		"enqueue email err=<nil>",
		"job email trace=req/email attempt=1/5 err=try again",
		"job email trace=req/email attempt=1/1 err=quiver: handler for email panicked: smtp down",
		"job email trace=req/email attempt=2/5 err=<nil>",
	}
	if !slices.Equal(events, want) {
		t.Fatalf("events:\n%q\nwant:\n%q", events, want)
	}
	if !slices.Equal(handlerSaw, []string{"job req/email", "job req/email", "job req/email"}) {
		t.Fatalf("handlers saw %q", handlerSaw)
	}
}
