package quiver_test

import (
	"context"
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
	"github.com/fletchhq/fletch/quiver/quivertest"
)

func TestMemory(t *testing.T) {
	quivertest.Run(t, func(_ *testing.T, now quivertest.Clock) quiver.Queue {
		return quiver.Memory(quiver.WithClock(now), quiver.WithPollInterval(5*time.Millisecond))
	})
}

func at(h, m int) time.Time { return time.Date(2026, 3, 4, h, m, 0, 0, time.UTC) } // a Wednesday

func TestCronNext(t *testing.T) {
	cases := []struct {
		expr  string
		after time.Time
		want  time.Time
	}{
		{"* * * * *", at(10, 0), at(10, 1)},
		{"*/15 * * * *", at(10, 0), at(10, 15)},
		{"*/15 * * * *", at(10, 46), at(11, 0)},
		{"30 2 * * *", at(3, 0), time.Date(2026, 3, 5, 2, 30, 0, 0, time.UTC)},
		{"0 9 * * 1-5", at(10, 0), time.Date(2026, 3, 5, 9, 0, 0, 0, time.UTC)},
		{"0 9 * * mon", at(10, 0), time.Date(2026, 3, 9, 9, 0, 0, 0, time.UTC)},
		{"0 9 * * 7", at(10, 0), time.Date(2026, 3, 8, 9, 0, 0, 0, time.UTC)},
		{"0 0 1 * *", at(10, 0), time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)},
		{"0 0 29 feb *", at(10, 0), time.Date(2028, 2, 29, 0, 0, 0, 0, time.UTC)},
		{"5,10 1-2 * * *", at(1, 5), at(1, 10)},
		{"0 0 13 * fri", at(10, 0), time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC)}, // dom OR dow
		{"10/20 * * * *", at(10, 0), at(10, 10)},
		{"0 12 31 dec *", at(10, 0), time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		s, err := quiver.Cron(c.expr)
		if err != nil {
			t.Errorf("%q: %v", c.expr, err)
			continue
		}
		if got := s.Next(c.after); !got.Equal(c.want) {
			t.Errorf("%q after %v: got %v, want %v", c.expr, c.after, got, c.want)
		}
	}
}

func TestCronNextIsStrictlyAfter(t *testing.T) {
	s, _ := quiver.Cron("0 * * * *")
	if got := s.Next(at(10, 0)); !got.Equal(at(11, 0)) {
		t.Fatalf("got %v", got)
	}
	if got := s.Next(at(10, 0).Add(30 * time.Second)); !got.Equal(at(11, 0)) {
		t.Fatalf("got %v", got)
	}
}

func TestCronRejectsBadExpressions(t *testing.T) {
	for _, e := range []string{"", "* * * *", "* * * * * *", "60 * * * *", "* 24 * * *", "* * 0 * *", "* * * 13 *",
		"* * * * 8", "*/0 * * * *", "5-1 * * * *", "a * * * *", "*/x * * * *", "0 0 31 feb *", "-1 * * * *"} {
		if _, err := quiver.Cron(e); err == nil {
			t.Errorf("Cron(%q) accepted", e)
		}
	}
}

func TestScheduleStrings(t *testing.T) {
	c, _ := quiver.Cron("  */5   * * * * ")
	if c.String() != "cron:*/5 * * * *" || quiver.Interval(time.Minute).String() != "interval:1m0s" {
		t.Fatalf("%q %q", c.String(), quiver.Interval(time.Minute).String())
	}
}

func TestEveryNeedsPeriodicQueue(t *testing.T) {
	var q quiver.Queue = noPeriodic{}
	if err := quiver.Every(q, "x", quiver.Interval(time.Second), func(context.Context) error { return nil }); err != quiver.ErrNoPeriodic {
		t.Fatalf("err = %v", err)
	}
}

type noPeriodic struct{ quiver.Queue }

func TestDefaultBackoff(t *testing.T) {
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	for i, w := range want {
		if got := quiver.DefaultBackoff(i + 1); got != w {
			t.Errorf("attempt %d: %v want %v", i+1, got, w)
		}
	}
	if quiver.DefaultBackoff(40) != time.Hour || quiver.DefaultBackoff(0) != time.Second {
		t.Fatal("backoff bounds")
	}
}

func TestDescribeMemory(t *testing.T) {
	d := quiver.Memory().Describe()
	if d.Provider != "quiver.memory" || d.Settings["concurrency"] != "4" {
		t.Fatalf("%+v", d)
	}
}
