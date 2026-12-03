package quiver_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

type welcomeJob struct{}

func (welcomeJob) Kind() string { return "welcome" }

func TestInspectorListsHandlersAndSchedules(t *testing.T) {
	q := quiver.Memory()
	quiver.Handle(q, func(context.Context, *quiver.Job[welcomeJob]) error { return nil })
	q.HandleRaw("audit", func(context.Context, *quiver.RawJob) error { return nil })
	if err := quiver.Every(q, "nightly", quiver.Interval(24*time.Hour), func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	in, ok := q.(quiver.Inspector)
	if !ok {
		t.Fatal("the memory queue does not implement Inspector")
	}
	if got := in.Kinds(); !slices.Equal(got, []string{"audit", "welcome"}) {
		t.Errorf("Kinds = %v", got)
	}
	want := []quiver.ScheduleInfo{{Name: "nightly", Spec: "interval:24h0m0s", Kind: "quiver.every:nightly"}}
	if got := in.Schedules(); !slices.Equal(got, want) {
		t.Errorf("Schedules = %v, want %v", got, want)
	}
}
