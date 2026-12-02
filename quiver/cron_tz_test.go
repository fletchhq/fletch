package quiver_test

import (
	"testing"
	"time"

	"github.com/fletchhq/fletch/quiver"
)

func TestCronInFollowsDenverAcrossDaylightSaving(t *testing.T) {
	den, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	utc := func(mo time.Month, d, h, m int) time.Time { return time.Date(2026, mo, d, h, m, 0, 0, time.UTC) }
	cases := []struct {
		expr  string
		after time.Time
		want  []time.Time
	}{
		// 5:00 local is 11:00Z under MDT and 12:00Z under MST (DST ends Nov 1).
		{"0 5 * * *", utc(time.October, 30, 12, 0), []time.Time{utc(time.October, 31, 11, 0), utc(time.November, 1, 12, 0), utc(time.November, 2, 12, 0)}},
		// 1:30 happens twice on Nov 1; a fixed time fires once.
		{"30 1 * * *", utc(time.October, 31, 12, 0), []time.Time{utc(time.November, 1, 7, 30), utc(time.November, 2, 8, 30)}},
		// An hourly schedule keeps firing every real hour through the repeat.
		{"0 * * * *", utc(time.November, 1, 6, 30), []time.Time{utc(time.November, 1, 7, 0), utc(time.November, 1, 8, 0), utc(time.November, 1, 9, 0)}},
		// 2:30 does not exist on Mar 8; the next 2:30 is Mar 9 (MDT).
		{"30 2 * * *", utc(time.March, 7, 19, 0), []time.Time{utc(time.March, 9, 8, 30)}},
		// 3:00 on Mar 8 is the first hour of MDT.
		{"0 3 * * *", utc(time.March, 8, 6, 0), []time.Time{utc(time.March, 8, 9, 0), utc(time.March, 9, 9, 0)}},
		// Weekday matching uses the local date: Monday 23:00 MST is Tuesday in UTC.
		{"0 23 * * mon", utc(time.November, 2, 0, 0), []time.Time{utc(time.November, 3, 6, 0)}},
	}
	for _, c := range cases {
		s, err := quiver.CronIn(c.expr, den)
		if err != nil {
			t.Fatalf("%q: %v", c.expr, err)
		}
		at := c.after
		for i, w := range c.want {
			at = s.Next(at)
			if !at.Equal(w) {
				t.Errorf("%q fire %d after %v: got %v, want %v", c.expr, i+1, c.after, at.UTC(), w)
				break
			}
		}
	}
}

func TestCronInStringAndDefaults(t *testing.T) {
	den, err := time.LoadLocation("America/Denver")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	s, _ := quiver.CronIn("0 5 * * *", den)
	if s.String() != "cron:0 5 * * * in America/Denver" {
		t.Fatalf("String = %q", s.String())
	}
	n, _ := quiver.CronIn("0 5 * * *", nil)
	u, _ := quiver.Cron("0 5 * * *")
	if n.String() != u.String() || n.String() != "cron:0 5 * * *" {
		t.Fatalf("nil location: %q vs %q", n.String(), u.String())
	}
	after := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	if !n.Next(after).Equal(u.Next(after)) {
		t.Fatal("CronIn(nil) differs from Cron")
	}
	if _, err := quiver.CronIn("0 0 31 feb *", den); err == nil {
		t.Fatal("never-firing expression accepted")
	}
}

func TestCronInHandlesMidnightSpringForward(t *testing.T) {
	hav, err := time.LoadLocation("America/Havana")
	if err != nil {
		t.Skipf("no tzdata: %v", err)
	}
	s, err := quiver.CronIn("0 5 9 3 *", hav)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan time.Time, 1)
	go func() { done <- s.Next(time.Date(2026, time.March, 7, 12, 0, 0, 0, hav)) }()
	select {
	case got := <-done:
		if want := time.Date(2026, time.March, 9, 5, 0, 0, 0, hav); !got.Equal(want) {
			t.Fatalf("Next = %v, want %v", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next did not return: midnight DST gap loops forever")
	}
}
