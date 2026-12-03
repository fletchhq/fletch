package quiver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ErrNoPeriodic is returned by Every and Schedule when the queue has no
// ScheduleDriver.
var ErrNoPeriodic = errors.New("quiver: queue does not support periodic jobs")

// ErrUnknownSchedule is returned by RunScheduleNow for a name that was not
// registered in this process.
var ErrUnknownSchedule = errors.New("quiver: unknown schedule")

// Spec computes when a schedule fires next.
type Spec interface {
	// Next returns the first run time strictly after the given time, or the
	// zero time when there is none.
	Next(after time.Time) time.Time
	// String is the stable form stored with the schedule; a change resets it.
	String() string
}

// Periodic is implemented by queues that can enqueue jobs on a Spec.
type Periodic interface {
	// ScheduleRaw enqueues job() on spec. kind is the kind job returns.
	// Across workers sharing one ScheduleDriver each occurrence is enqueued
	// once. Missed occurrences are skipped, not replayed.
	ScheduleRaw(name, kind string, spec Spec, job func() EnqueueItem) error
}

// Schedule enqueues fn() on spec as a real T job, so each occurrence gets
// T's defaults, retries, history, and Run Now in tools. name identifies the
// schedule across restarts and workers.
func Schedule[T JobArgs](q Queue, name string, spec Spec, fn func() T, opts ...EnqueueOption) error {
	p, ok := q.(Periodic)
	if !ok {
		return ErrNoPeriodic
	}
	if fn == nil {
		return errors.New("quiver: Schedule needs a function")
	}
	var zero T
	return p.ScheduleRaw(name, zero.Kind(), spec, func() EnqueueItem { return NewEnqueueItem(fn(), opts...) })
}

// Every runs fn on spec, once per occurrence, without retries. For work
// that needs retries or arguments, use Schedule.
func Every(q Queue, name string, spec Spec, fn func(context.Context) error) error {
	p, ok := q.(Periodic)
	if !ok {
		return ErrNoPeriodic
	}
	if fn == nil {
		return errors.New("quiver: Every needs a function")
	}
	kind := everyPrefix + name
	if err := p.ScheduleRaw(name, kind, spec, func() EnqueueItem {
		return EnqueueItem{Kind: kind, Payload: []byte("null"), Options: EnqueueOptions{MaxAttempts: 1}}
	}); err != nil {
		return err
	}
	q.HandleRaw(kind, func(ctx context.Context, _ *RawJob) error { return fn(ctx) })
	return nil
}

func (e *engine) ScheduleRaw(name, kind string, spec Spec, job func() EnqueueItem) error {
	if name == "" || spec == nil || job == nil || kind == "" {
		return errors.New("quiver: a schedule needs a name, a spec, and a job")
	}
	if e.sched == nil {
		return ErrNoPeriodic
	}
	if v, ok := spec.(interface{ validate() error }); ok {
		if err := v.validate(); err != nil {
			return err
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.periodic[name] = &periodic{spec: spec, kind: kind, job: job, anchor: e.cfg.Clock()}
	return nil
}

func (e *engine) Schedules() []ScheduleInfo {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]ScheduleInfo, 0, len(e.periodic))
	for _, name := range slices.Sorted(maps.Keys(e.periodic)) {
		p := e.periodic[name]
		out = append(out, ScheduleInfo{Name: name, Spec: p.spec.String(), Kind: p.kind})
	}
	return out
}

// occurrence is the job one firing of a schedule enqueues.
func occurrence(name string, p *periodic) EnqueueItem {
	item := p.job()
	item.Options.Meta = maps.Clone(item.Options.Meta)
	if item.Options.Meta == nil {
		item.Options.Meta = map[string]string{}
	}
	item.Options.Meta[ScheduleMetaKey] = name
	return item
}

func (e *engine) tickSchedules(ctx context.Context) error {
	e.mu.RLock()
	if len(e.periodic) == 0 {
		e.mu.RUnlock()
		return nil
	}
	type entry struct {
		p      *periodic
		synced bool
		anchor time.Time
	}
	local := map[string]entry{}
	for name, p := range e.periodic {
		local[name] = entry{p, p.synced, p.anchor}
	}
	e.mu.RUnlock()

	now := e.cfg.Clock()
	for name, en := range local {
		if en.synced {
			continue
		}
		if err := e.sched.RegisterSchedule(ctx, name, en.p.spec.String(), nextOrFar(en.p.spec, en.anchor)); err != nil {
			return err
		}
		e.mu.Lock()
		if e.periodic[name] == en.p {
			en.p.synced = true
		}
		e.mu.Unlock()
	}
	due, err := e.sched.DueSchedules(ctx, now)
	if err != nil {
		return err
	}
	for _, d := range due {
		en, ok := local[d.Name]
		if !ok {
			continue
		}
		next := nextOrFar(en.p.spec, now)
		won, err := e.sched.AdvanceSchedule(ctx, d.Name, d.Next, next)
		if err != nil {
			return err
		}
		if !won {
			continue
		}
		if _, err := e.EnqueueRaw(ctx, occurrence(d.Name, en.p)); err != nil {
			if _, rerr := e.sched.AdvanceSchedule(context.WithoutCancel(ctx), d.Name, next, d.Next); rerr != nil {
				err = errors.Join(err, rerr)
			}
			return err
		}
	}
	return nil
}

func nextOrFar(s Spec, now time.Time) time.Time {
	if n := s.Next(now); !n.IsZero() {
		return n
	}
	return now.AddDate(100, 0, 0)
}

type intervalSchedule struct{ d time.Duration }

// Interval returns a schedule that fires every d, counted from when the
// previous occurrence was scheduled to the next tick.
func Interval(d time.Duration) Spec { return intervalSchedule{d} }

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
func Cron(expr string) (Spec, error) { return CronIn(expr, time.UTC) }

// CronIn is Cron with the fields read on the wall clock of loc (nil is UTC),
// so "0 5 * * *" in America/Denver fires at 5:00 local time on both sides of
// a daylight saving change. A wall time that a change skips (2:30 on the
// spring-forward night) does not fire that day. A wall time that a change
// repeats fires once, unless the hour field starts with *: then it fires in
// both passes, so "*/15 * * * *" keeps firing every 15 minutes of real time.
func CronIn(expr string, loc *time.Location) (Spec, error) {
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
