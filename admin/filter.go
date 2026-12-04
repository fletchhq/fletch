package admin

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/nock"
)

// Filter narrows an index. All active filters AND together. Build one with
// FilterIn, FilterBool, FilterDateRange, FilterDateRangeOn,
// FilterNumberRange, FilterBelongsTo, FilterSelect, or FilterCustom.
type Filter interface {
	filterDef() *filterDef
}

// FilterInput is the control a custom filter shows.
type FilterInput string

const (
	FilterInputText   FilterInput = "text"
	FilterInputSelect FilterInput = "select"
	FilterInputBool   FilterInput = "bool"
	FilterInputDates  FilterInput = "daterange"
	FilterInputNumber FilterInput = "numberrange"
)

type filterDef struct {
	key, label string
	input      FilterInput
	opts       []Option
	multiple   bool
	// expr compiles a validated value; nil passes the value to custom
	// repositories as a FilterValue only.
	expr func(ctx context.Context, v FilterValue) (nock.Expr, error)
	// check validates one submitted value.
	check  func(s string) bool
	target func(p *Panel) (resourceRT, error)
	errs   []error
}

func (f *filterDef) filterDef() *filterDef { return f }

const maxFilterValues = 50

// parse turns the URL form of a filter, such as "paid,shipped" or
// "2026-12-01..2026-12-31", into a FilterValue. ok is false when nothing
// valid remains.
func (f *filterDef) parse(raw string) (FilterValue, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2000 {
		return FilterValue{}, false
	}
	switch f.input {
	case FilterInputBool:
		switch raw {
		case "true", "1":
			return FilterValue{Key: f.key, Op: "eq", Values: []string{"true"}}, true
		case "false", "0":
			return FilterValue{Key: f.key, Op: "eq", Values: []string{"false"}}, true
		}
		return FilterValue{}, false
	case FilterInputDates, FilterInputNumber:
		from, to, ok := strings.Cut(raw, "..")
		if !ok {
			return FilterValue{}, false
		}
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if (from == "" && to == "") || (from != "" && !f.check(from)) || (to != "" && !f.check(to)) {
			return FilterValue{}, false
		}
		return FilterValue{Key: f.key, Op: "range", Values: []string{from, to}}, true
	case FilterInputText:
		if f.check != nil && !f.check(raw) {
			return FilterValue{}, false
		}
		return FilterValue{Key: f.key, Op: "eq", Values: []string{raw}}, true
	}
	var vals []string
	for _, s := range strings.Split(raw, ",") {
		s = strings.TrimSpace(s)
		if s == "" || slices.Contains(vals, s) || (f.check != nil && !f.check(s)) {
			continue
		}
		vals = append(vals, s)
		if len(vals) == maxFilterValues || (!f.multiple && f.input == FilterInputSelect) {
			break
		}
	}
	if len(vals) == 0 {
		return FilterValue{}, false
	}
	return FilterValue{Key: f.key, Op: "in", Values: vals}, true
}

// format is the URL form of v.
func (f *filterDef) format(v FilterValue) string {
	if v.Op == "range" && len(v.Values) == 2 {
		return v.Values[0] + ".." + v.Values[1]
	}
	return strings.Join(v.Values, ",")
}

func newFilter(key, label string, input FilterInput) *filterDef {
	f := &filterDef{key: key, label: label, input: input}
	if !validName(key) {
		f.errs = append(f.errs, fmt.Errorf("filter key %q must be lower snake case", key))
	}
	if f.label == "" {
		f.label = humanize(key)
	}
	return f
}

func optionCheck(opts []Option) func(string) bool {
	return func(s string) bool {
		o, ok := findOption(opts, s)
		return ok && !o.disabled
	}
}

// parseValue reads s as a V: string, bool, or a whole or decimal number.
func parseValue[V any](s string) (V, bool) {
	var v V
	switch p := any(&v).(type) {
	case *string:
		*p = s
	case *bool:
		b, err := strconv.ParseBool(s)
		if err != nil {
			return v, false
		}
		*p = b
	case *int, *int8, *int16, *int32, *int64:
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return v, false
		}
		switch q := p.(type) {
		case *int:
			*q = int(n)
		case *int8:
			*q = int8(n)
		case *int16:
			*q = int16(n)
		case *int32:
			*q = int32(n)
		case *int64:
			*q = n
		}
	case *float64:
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return v, false
		}
		*p = f
	default:
		return v, false
	}
	return v, true
}

func parseValues[V any](ss []string) ([]V, error) {
	out := make([]V, 0, len(ss))
	for _, s := range ss {
		v, ok := parseValue[V](s)
		if !ok {
			return nil, fmt.Errorf("admin: filter value %q", s)
		}
		out = append(out, v)
	}
	return out, nil
}

func scalarType[V any]() bool {
	_, ok := parseValue[V]("1")
	var zero V
	_, isBool := any(zero).(bool)
	return ok || isBool
}

// FilterIn filters col to the chosen options; several choices are an IN.
func FilterIn[V comparable](col nock.Col[V], label string, opts ...Option) Filter {
	f := newFilter(col.ColumnName(), label, FilterInputSelect)
	f.opts, f.multiple, f.check = opts, true, optionCheck(opts)
	if !scalarType[V]() {
		f.errs = append(f.errs, fmt.Errorf("filter %q: FilterIn needs a string, bool, or number column", f.key))
	}
	f.expr = func(_ context.Context, v FilterValue) (nock.Expr, error) {
		vs, err := parseValues[V](v.Values)
		if err != nil {
			return nil, err
		}
		return col.In(vs...), nil
	}
	return f
}

// FilterBool filters col to true or false.
func FilterBool(col nock.Col[bool], label string) Filter {
	f := newFilter(col.ColumnName(), label, FilterInputBool)
	f.expr = func(_ context.Context, v FilterValue) (nock.Expr, error) {
		return col.Eq(v.Values[0] == "true"), nil
	}
	return f
}

func validDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}

func validNumber(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	return err == nil
}

// FilterDateRange is a date range filter that custom repositories read
// from ListQuery.Filters with DateRange.
func FilterDateRange(key, label string) Filter {
	f := newFilter(key, label, FilterInputDates)
	f.check = validDate
	return f
}

// FilterDateRangeOn filters a time column to the chosen dates, inclusive,
// in the panel's time zone.
func FilterDateRangeOn(col nock.Col[time.Time], label string) Filter {
	f := newFilter(col.ColumnName(), label, FilterInputDates)
	f.check = validDate
	f.expr = func(ctx context.Context, v FilterValue) (nock.Expr, error) {
		from, to := DateRange(ctx, v)
		var es []nock.Expr
		if !from.IsZero() {
			es = append(es, col.Gte(from.UTC()))
		}
		if !to.IsZero() {
			es = append(es, col.Lt(to.UTC()))
		}
		return nock.And(es...), nil
	}
	return f
}

// DateRange returns the bounds of a date range filter in the panel's time
// zone: from is the start of the first day and to the start of the day
// after the last, so rows match when from <= t < to. A zero bound is open.
func DateRange(ctx context.Context, v FilterValue) (from, to time.Time) {
	loc := time.UTC
	if p := panelFrom(ctx); p != nil && p.tz != nil {
		loc = p.tz
	}
	if len(v.Values) != 2 {
		return
	}
	if t, err := time.ParseInLocation(time.DateOnly, v.Values[0], loc); err == nil {
		from = t
	}
	if t, err := time.ParseInLocation(time.DateOnly, v.Values[1], loc); err == nil {
		to = t.AddDate(0, 0, 1)
	}
	return
}

// FilterNumberRange filters col to an inclusive range; either end may be
// open.
func FilterNumberRange[N Numeric](col nock.Col[N], label string) Filter {
	f := newFilter(col.ColumnName(), label, FilterInputNumber)
	f.check = validNumber
	f.expr = func(_ context.Context, v FilterValue) (nock.Expr, error) {
		var es []nock.Expr
		for i, s := range v.Values {
			if s == "" {
				continue
			}
			n, err := strconv.ParseFloat(s, 64)
			if err != nil {
				return nil, err
			}
			if i == 0 {
				es = append(es, col.Gte(N(n)))
			} else {
				es = append(es, col.Lte(N(n)))
			}
		}
		return nock.And(es...), nil
	}
	return f
}

// FilterBelongsTo filters col to rows of target, picked with a search box
// that runs as the current subject.
func FilterBelongsTo[RID comparable, R any](col nock.Col[RID], label string, target *Resource[R, RID]) Filter {
	f := newFilter(col.ColumnName(), label, FilterInputSelect)
	f.multiple = true
	parse := defaultIDCodec[RID]()
	f.check = func(s string) bool { _, err := parse.parse(s); return err == nil }
	f.target = targetOf(target)
	f.expr = func(_ context.Context, v FilterValue) (nock.Expr, error) {
		ids := make([]RID, 0, len(v.Values))
		for _, s := range v.Values {
			id, err := parse.parse(s)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return col.In(ids...), nil
	}
	return f
}

// SelectFilter is a key-only select filter for custom repositories.
type SelectFilter struct{ def *filterDef }

// FilterSelect is a select filter that custom repositories read from
// ListQuery.Filters. Values are checked against opts.
func FilterSelect(key, label string, opts ...Option) *SelectFilter {
	f := newFilter(key, label, FilterInputSelect)
	f.opts, f.check = opts, optionCheck(opts)
	return &SelectFilter{f}
}

// Multiple lets the filter take several values, an IN.
func (f *SelectFilter) Multiple() *SelectFilter { f.def.multiple = true; return f }

func (f *SelectFilter) filterDef() *filterDef { return f.def }

// FilterCustom compiles its own condition from the submitted value. input
// picks the control; a select input offers no choices, so use text, bool,
// daterange, or numberrange.
func FilterCustom(key, label string, input FilterInput, fn func(ctx context.Context, v FilterValue) (nock.Expr, error)) Filter {
	f := newFilter(key, label, input)
	switch input {
	case FilterInputDates:
		f.check = validDate
	case FilterInputNumber:
		f.check = validNumber
	case FilterInputText, FilterInputBool:
	default:
		f.errs = append(f.errs, fmt.Errorf("filter %q: FilterCustom needs a text, bool, daterange, or numberrange input", key))
	}
	if fn == nil {
		f.errs = append(f.errs, fmt.Errorf("filter %q has no function", key))
	}
	f.expr = fn
	return f
}

var errBadFilter = errors.New("admin: bad filter value")
