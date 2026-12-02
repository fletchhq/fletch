package quiver

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Schedule computes when a periodic job runs next.
type Schedule interface {
	// Next returns the first run time strictly after the given time, or the
	// zero time when there is none.
	Next(after time.Time) time.Time
	// String is the stable form stored with the schedule; a change resets it.
	String() string
}

// Periodic is implemented by queues that can run jobs on a Schedule.
type Periodic interface {
	// EveryRaw runs fn on the schedule. Across several workers sharing one
	// store, each occurrence runs once. Missed occurrences are skipped, not
	// replayed.
	EveryRaw(name string, s Schedule, fn func(context.Context) error) error
}

// Every runs fn on sched. name identifies the schedule across restarts and
// workers.
func Every(q Queue, name string, sched Schedule, fn func(context.Context) error) error {
	p, ok := q.(Periodic)
	if !ok {
		return ErrNoPeriodic
	}
	return p.EveryRaw(name, sched, fn)
}

type intervalSchedule struct{ d time.Duration }

// Interval returns a schedule that fires every d, counted from when the
// previous occurrence was scheduled to the next tick.
func Interval(d time.Duration) Schedule { return intervalSchedule{d} }

func (s intervalSchedule) Next(after time.Time) time.Time { return after.Add(s.d) }
func (s intervalSchedule) String() string                 { return "interval:" + s.d.String() }
func (s intervalSchedule) validate() error {
	if s.d <= 0 {
		return errors.New("quiver: interval must be positive")
	}
	return nil
}

type cronSchedule struct {
	spec                     string
	loc                      *time.Location
	min, hour, dom, mon, dow uint64
	domStar, dowStar         bool
	hourStar                 bool
}

// Cron parses a standard 5-field expression: minute hour day-of-month month
// day-of-week. Fields accept *, lists, ranges, and steps (*/5, 1-10/2), and
// month and weekday names (jan, mon). A day matches when day-of-month or
// day-of-week matches if both are restricted. Times are in UTC; CronIn
// takes a time zone.
func Cron(expr string) (Schedule, error) { return CronIn(expr, time.UTC) }

// CronIn is Cron with the fields read on the wall clock of loc (nil is UTC),
// so "0 5 * * *" in America/Denver fires at 5:00 local time on both sides of
// a daylight saving change. A wall time that a change skips (2:30 on the
// spring-forward night) does not fire that day. A wall time that a change
// repeats fires once, unless the hour field starts with *: then it fires in
// both passes, so "*/15 * * * *" keeps firing every 15 minutes of real time.
func CronIn(expr string, loc *time.Location) (Schedule, error) {
	if loc == nil {
		loc = time.UTC
	}
	f := strings.Fields(expr)
	if len(f) != 5 {
		return nil, fmt.Errorf("quiver: cron %q: want 5 fields, got %d", expr, len(f))
	}
	c := &cronSchedule{spec: "cron:" + strings.Join(f, " "), loc: loc}
	if loc != time.UTC {
		c.spec += " in " + loc.String()
	}
	var err error
	if c.min, _, err = parseField(f[0], 0, 59, nil); err != nil {
		return nil, fmt.Errorf("quiver: cron minute: %w", err)
	}
	if c.hour, c.hourStar, err = parseField(f[1], 0, 23, nil); err != nil {
		return nil, fmt.Errorf("quiver: cron hour: %w", err)
	}
	if c.dom, c.domStar, err = parseField(f[2], 1, 31, nil); err != nil {
		return nil, fmt.Errorf("quiver: cron day of month: %w", err)
	}
	months := map[string]int{"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6, "jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12}
	if c.mon, _, err = parseField(f[3], 1, 12, months); err != nil {
		return nil, fmt.Errorf("quiver: cron month: %w", err)
	}
	days := map[string]int{"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6}
	if c.dow, c.dowStar, err = parseField(f[4], 0, 7, days); err != nil {
		return nil, fmt.Errorf("quiver: cron day of week: %w", err)
	}
	if c.dow&(1<<7) != 0 {
		c.dow = c.dow&^(1<<7) | 1
	}
	if c.Next(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return nil, fmt.Errorf("quiver: cron %q never fires", expr)
	}
	return c, nil
}

func parseField(s string, lo, hi int, names map[string]int) (mask uint64, star bool, err error) {
	star = strings.HasPrefix(s, "*")
	value := func(v string) (int, error) {
		if n, ok := names[strings.ToLower(v)]; ok {
			return n, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			return 0, fmt.Errorf("value %q out of range %d-%d", v, lo, hi)
		}
		return n, nil
	}
	for part := range strings.SplitSeq(s, ",") {
		rng, stepStr, hasStep := strings.Cut(part, "/")
		step := 1
		if hasStep {
			step, err = strconv.Atoi(stepStr)
			if err != nil || step <= 0 {
				return 0, false, fmt.Errorf("bad step %q", stepStr)
			}
		}
		var a, b int
		switch {
		case rng == "*":
			a, b = lo, hi
		case strings.Contains(rng, "-"):
			x, y, _ := strings.Cut(rng, "-")
			if a, err = value(x); err != nil {
				return 0, false, err
			}
			if b, err = value(y); err != nil {
				return 0, false, err
			}
			if a > b {
				return 0, false, fmt.Errorf("range %q is backwards", rng)
			}
		default:
			if a, err = value(rng); err != nil {
				return 0, false, err
			}
			b = a
			if hasStep {
				b = hi
			}
		}
		for v := a; v <= b; v += step {
			mask |= 1 << uint(v)
		}
	}
	return mask, star, nil
}

func (c *cronSchedule) String() string { return c.spec }

func (c *cronSchedule) dayMatches(t time.Time) bool {
	dom := c.dom&(1<<uint(t.Day())) != 0
	dow := c.dow&(1<<uint(t.Weekday())) != 0
	switch {
	case c.domStar && c.dowStar:
		return true
	case c.domStar:
		return dow
	case c.dowStar:
		return dom
	default:
		return dom || dow
	}
}

func (c *cronSchedule) Next(after time.Time) time.Time {
	loc := c.loc
	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(8, 0, 0)
	for t.Before(limit) {
		switch {
		case c.mon&(1<<uint(t.Month())) == 0:
			t = dayStart(t, t.Year(), t.Month()+1, 1)
		case !c.dayMatches(t):
			t = dayStart(t, t.Year(), t.Month(), t.Day()+1)
		case c.hour&(1<<uint(t.Hour())) == 0:
			t = nextHour(t)
		case c.min&(1<<uint(t.Minute())) == 0, !c.hourStar && repeatedWallTime(t):
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}

// dayStart is the first instant of local date y-m-d that is after t. Where
// daylight saving time starts at midnight, as in America/Havana, time.Date
// can resolve 00:00 to the previous evening, so it steps forward a minute at
// a time to the first instant that falls on that date.
func dayStart(t time.Time, y int, m time.Month, d int) time.Time {
	loc := t.Location()
	noon := time.Date(y, m, d, 12, 0, 0, 0, loc)
	y, m, d = noon.Date()
	n := time.Date(y, m, d, 0, 0, 0, 0, loc)
	for {
		ny, nm, nd := n.Date()
		if ny == y && nm == m && nd == d && n.After(t) {
			return n
		}
		if !n.Before(noon) {
			return t.Truncate(time.Minute).Add(time.Minute)
		}
		n = n.Add(time.Minute)
	}
}

// nextHour is the start of the wall-clock hour after t's. Going through
// time.Date skips an hour a daylight saving change removes.
func nextHour(t time.Time) time.Time {
	n := time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, t.Location())
	if !n.After(t) {
		n = t.Truncate(time.Minute).Add(time.Minute)
	}
	return n
}

// repeatedWallTime reports whether t's wall-clock time already happened
// earlier, as in the hour repeated when daylight saving time ends.
func repeatedWallTime(t time.Time) bool {
	_, off := t.Zone()
	_, before := t.Add(-24 * time.Hour).Zone()
	if before <= off {
		return false
	}
	earlier := t.Add(-time.Duration(before-off) * time.Second)
	_, eoff := earlier.Zone()
	return eoff == before
}
