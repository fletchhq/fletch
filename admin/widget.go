package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/admin/ui"
	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/crest"
)

// Range is the period a metric is computed over: [From, To) in the
// panel's time zone. Key names the RangeDef it came from, such as "30d".
type Range struct {
	From, To time.Time
	Key      string
}

// Previous is the range of the same length that ends where r starts.
func (r Range) Previous() Range {
	return Range{From: r.From.Add(-r.To.Sub(r.From)), To: r.From, Key: r.Key}
}

// RangeDef is a period a dashboard offers, resolved against the clock and
// the panel's time zone each time a metric runs.
type RangeDef struct {
	Key, Label string
	// Compare describes the previous range, as in "compared to previous 30 days".
	Compare string
	resolve func(now time.Time) (from, to time.Time)
}

// Resolve returns the range at now, in now's location.
func (d RangeDef) Resolve(now time.Time) Range {
	from, to := d.resolve(now)
	return Range{From: from, To: to, Key: d.Key}
}

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

// Days is the last n days, today included.
func Days(n int) RangeDef {
	return RangeDef{
		Key: strconv.Itoa(n) + "d", Label: strconv.Itoa(n) + "d", Compare: "previous " + strconv.Itoa(n) + " days",
		resolve: func(now time.Time) (time.Time, time.Time) {
			end := midnight(now).AddDate(0, 0, 1)
			return end.AddDate(0, 0, -max(n, 1)), end
		},
	}
}

var (
	// Today is the current day.
	Today = RangeDef{Key: "today", Label: "Today", Compare: "yesterday", resolve: func(now time.Time) (time.Time, time.Time) {
		d := midnight(now)
		return d, d.AddDate(0, 0, 1)
	}}
	// MonthToDate is the current month through today.
	MonthToDate = RangeDef{Key: "mtd", Label: "MTD", Compare: "the previous period", resolve: func(now time.Time) (time.Time, time.Time) {
		return time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()), midnight(now).AddDate(0, 0, 1)
	}}
	// QuarterToDate is the current quarter through today.
	QuarterToDate = RangeDef{Key: "qtd", Label: "QTD", Compare: "the previous period", resolve: func(now time.Time) (time.Time, time.Time) {
		q := (int(now.Month())-1)/3*3 + 1
		return time.Date(now.Year(), time.Month(q), 1, 0, 0, 0, 0, now.Location()), midnight(now).AddDate(0, 0, 1)
	}}
	// YearToDate is the current year through today.
	YearToDate = RangeDef{Key: "ytd", Label: "YTD", Compare: "the previous period", resolve: func(now time.Time) (time.Time, time.Time) {
		return time.Date(now.Year(), 1, 1, 0, 0, 0, 0, now.Location()), midnight(now).AddDate(0, 0, 1)
	}}
)

var defaultRanges = []RangeDef{Days(7), Days(30), Days(90), YearToDate}

// ValueResult is a figure for a range and the range before it. Values are
// integers: cents, counts, or basis points.
type ValueResult struct{ Current, Previous int64 }

// Point is one value of a trend, at the start of its bucket.
type Point struct {
	At    time.Time
	Value int64
}

// Slice is one part of a partition. Tone colors it; without one it takes
// the next series color.
type Slice struct {
	Label string
	Value int64
	Tone  Tone
}

// Column is one column of a TableWidget. Link makes the cell a link.
type Column[T any] struct {
	Label   string
	Cell    func(*T) string
	Link    func(*T) string
	Numeric bool
}

// Bucket is the width of one trend point.
type Bucket string

const (
	Day   Bucket = "day"
	Week  Bucket = "week"
	Month Bucket = "month"
)

func (b Bucket) start(t time.Time) time.Time {
	d := midnight(t)
	switch b {
	case Week:
		return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
	case Month:
		return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, d.Location())
	}
	return d
}

func (b Bucket) next(t time.Time) time.Time {
	switch b {
	case Week:
		return t.AddDate(0, 0, 7)
	case Month:
		return t.AddDate(0, 1, 0)
	}
	return t.AddDate(0, 0, 1)
}

func (b Bucket) adjective() string {
	switch b {
	case Week:
		return "weekly"
	case Month:
		return "monthly"
	}
	return "daily"
}

func (b Bucket) label(t time.Time) string {
	if b == Month {
		return t.Format("Jan 2006")
	}
	return t.Format("Jan 2")
}

// buckets lists the bucket starts that overlap r.
func (b Bucket) buckets(r Range) []time.Time {
	var out []time.Time
	for t := b.start(r.From); t.Before(r.To) && len(out) < 400; t = b.next(t) {
		out = append(out, t)
	}
	return out
}

// fill returns one point per bucket of r, summing the points that fall in
// each and zero where none do.
func (b Bucket) fill(r Range, pts []Point, loc *time.Location) []Point {
	starts := b.buckets(r)
	sums := make([]int64, len(starts))
	for _, p := range pts {
		at := b.start(p.At.In(loc))
		if i, ok := slices.BinarySearchFunc(starts, at, func(a, b time.Time) int { return a.Compare(b) }); ok {
			sums[i] += p.Value
		}
	}
	out := make([]Point, len(starts))
	for i, t := range starts {
		out[i] = Point{At: t, Value: sums[i]}
	}
	return out
}

// FormatCount shows an integer with thousands separators.
func FormatCount(v int64) string {
	s := groupDigits(strconv.FormatInt(abs64(v), 10))
	if v < 0 {
		return "-" + s
	}
	return s
}

// FormatPercentBP shows basis points as a percentage: 1234 is "12.34%".
func FormatPercentBP(v int64) string {
	sign := ""
	if v < 0 {
		sign, v = "-", -v
	}
	return fmt.Sprintf("%s%d.%02d%%", sign, v/100, v%100)
}

// FormatMoney shows minor units of currency code, as in "$1,234.50".
func FormatMoney(code string) func(int64) string {
	return func(v int64) string { return formatMoney(v, code) }
}

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

type metricKind string

const (
	kindValue     metricKind = "value"
	kindTrend     metricKind = "trend"
	kindPartition metricKind = "partition"
	kindTable     metricKind = "table"
)

// Metric is a dashboard widget. Build one with ValueMetric, TrendMetric,
// PartitionMetric, or TableWidget and place it with WithDashboard,
// Resource.Cards, or WidgetOf on a custom page.
type Metric struct {
	key, label  string
	kind        metricKind
	value       func(ctx context.Context, r Range) (ValueResult, error)
	trend       func(ctx context.Context, r Range) ([]Point, error)
	part        func(ctx context.Context, r Range) ([]Slice, error)
	table       func(ctx context.Context) ([]ui.Column, []ui.WidgetRow, error)
	ranges      []RangeDef
	format      func(int64) string
	bars        bool
	bucket      Bucket
	can         rbac.Permission
	width       int
	refresh     time.Duration
	link        string
	linkLabel   string
	lowerBetter bool
	shape       string
	help        string
	errs        []error
}

var metricKeyRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*$`)

func newMetric(key, label string, kind metricKind) *Metric {
	m := &Metric{key: key, label: label, kind: kind, format: FormatCount, bucket: Day, width: 1, refresh: time.Minute}
	if !metricKeyRE.MatchString(key) {
		m.errs = append(m.errs, fmt.Errorf("metric key %q must match [a-z][a-z0-9_-]*", key))
	}
	if kind != kindTable {
		m.ranges = defaultRanges
	}
	if kind == kindTrend || kind == kindTable {
		m.width = 2
	}
	return m
}

// ValueMetric is a figure with its change from the previous range.
func ValueMetric(key, label string, fn func(ctx context.Context, r Range) (ValueResult, error)) *Metric {
	m := newMetric(key, label, kindValue)
	m.value = fn
	return m
}

// TrendMetric is a line or bar chart of points over a range.
func TrendMetric(key, label string, fn func(ctx context.Context, r Range) ([]Point, error)) *Metric {
	m := newMetric(key, label, kindTrend)
	m.trend = fn
	return m
}

// PartitionMetric shows how a total splits: a donut for up to six slices,
// a stacked bar for more, with the smallest beyond eight as "Other".
func PartitionMetric(key, label string, fn func(ctx context.Context, r Range) ([]Slice, error)) *Metric {
	m := newMetric(key, label, kindPartition)
	m.part = fn
	return m
}

// TableWidget is a short table of rows, such as the latest orders.
func TableWidget[T any](key, label string, fn func(ctx context.Context) ([]T, error), cols ...Column[T]) *Metric {
	m := newMetric(key, label, kindTable)
	if len(cols) == 0 {
		m.errs = append(m.errs, fmt.Errorf("table widget %q has no columns", key))
	}
	m.table = func(ctx context.Context) ([]ui.Column, []ui.WidgetRow, error) {
		rows, err := fn(ctx)
		if err != nil {
			return nil, nil, err
		}
		head := make([]ui.Column, len(cols))
		for i, c := range cols {
			head[i] = ui.Column{Label: c.Label, Numeric: c.Numeric}
		}
		out := make([]ui.WidgetRow, 0, min(len(rows), maxTableRows))
		for i := range rows {
			if i == maxTableRows {
				break
			}
			r := ui.WidgetRow{Cells: make([]ui.WidgetCell, len(cols))}
			for j, c := range cols {
				cell := ui.WidgetCell{Numeric: c.Numeric}
				if c.Cell != nil {
					cell.Text = c.Cell(&rows[i])
				}
				if c.Link != nil {
					if href := c.Link(&rows[i]); safeHref(href) {
						cell.Href = href
					}
				}
				r.Cells[j] = cell
			}
			out = append(out, r)
		}
		return head, out, nil
	}
	return m
}

const maxTableRows = 25

func safeHref(h string) bool {
	return strings.HasPrefix(h, "/") && !strings.HasPrefix(h, "//") || strings.HasPrefix(h, "https://") || strings.HasPrefix(h, "http://")
}

// Ranges sets the periods the metric offers; the first is its default.
func (m *Metric) Ranges(defs ...RangeDef) *Metric {
	if len(defs) == 0 {
		m.errs = append(m.errs, fmt.Errorf("metric %q: Ranges needs at least one range", m.key))
	}
	m.ranges = slices.Clone(defs)
	return m
}

// Format shows values with fn, such as FormatMoney("USD"). Default
// FormatCount.
func (m *Metric) Format(fn func(int64) string) *Metric {
	if fn != nil {
		m.format = fn
	}
	return m
}

// Line draws a trend as a line. It is the default.
func (m *Metric) Line() *Metric { m.bars = false; return m }

// Bars draws a trend as bars.
func (m *Metric) Bars() *Metric { m.bars = true; return m }

// Bucket sets the width of a trend's points. Default Day.
func (m *Metric) Bucket(b Bucket) *Metric {
	if b != Day && b != Week && b != Month {
		m.errs = append(m.errs, fmt.Errorf("metric %q: unknown bucket %q", m.key, b))
	}
	m.bucket = b
	return m
}

// Donut draws a partition as a donut whatever its size.
func (m *Metric) Donut() *Metric { m.shape = "donut"; return m }

// Stacked draws a partition as a stacked bar whatever its size.
func (m *Metric) Stacked() *Metric { m.shape = "stacked"; return m }

// Can shows the widget only to subjects with perm.
func (m *Metric) Can(perm rbac.Permission) *Metric { m.can = perm; return m }

// Width is how many of the dashboard's four columns the widget spans.
func (m *Metric) Width(n int) *Metric {
	if n < 1 || n > 4 {
		m.errs = append(m.errs, fmt.Errorf("metric %q: Width %d must be 1 to 4", m.key, n))
	}
	m.width = n
	return m
}

// Refresh is how long a result is reused for the same range and roles.
// Default one minute; 0 computes it on every view.
func (m *Metric) Refresh(d time.Duration) *Metric { m.refresh = max(d, 0); return m }

// Link adds a link to the widget's header, such as a lens of the index.
func (m *Metric) Link(url string, label ...string) *Metric {
	if !safeHref(url) {
		m.errs = append(m.errs, fmt.Errorf("metric %q: Link %q must be a path or an http(s) URL", m.key, url))
	}
	m.link = url
	if len(label) > 0 {
		m.linkLabel = label[0]
	}
	return m
}

// LowerIsBetter shows a falling value as good news.
func (m *Metric) LowerIsBetter() *Metric { m.lowerBetter = true; return m }

// Help is a short note under the title.
func (m *Metric) Help(s string) *Metric { m.help = s; return m }

// Key returns the metric's key.
func (m *Metric) Key() string { return m.key }

func (m *Metric) rangeDef(key string) RangeDef {
	for _, d := range m.ranges {
		if d.Key == key {
			return d
		}
	}
	if len(m.ranges) > 0 {
		return m.ranges[0]
	}
	return Days(30)
}

// WithClock sets the clock dashboard ranges resolve against, for tests and
// screenshots. Default time.Now.
func WithClock(now func() time.Time) PanelOption { return func(p *Panel) { p.clock = now } }

// WithDashboard places widgets on the panel's overview, in order.
func WithDashboard(ms ...*Metric) PanelOption {
	return func(p *Panel) {
		for _, m := range ms {
			if m == nil {
				p.defErrs = append(p.defErrs, errors.New("WithDashboard: nil metric"))
				continue
			}
			p.defErrs = append(p.defErrs, m.errs...)
			p.widgets = append(p.widgets, m)
		}
	}
}

// Cards places widgets above the resource's index.
func (r *Resource[T, ID]) Cards(ms ...*Metric) *Resource[T, ID] {
	for _, m := range ms {
		if m == nil {
			r.meta.errs = append(r.meta.errs, errors.New("Cards: nil metric"))
			continue
		}
		r.meta.errs = append(r.meta.errs, m.errs...)
		r.meta.cards = append(r.meta.cards, m)
	}
	return r
}

const widgetBudget = 2 * time.Second

type widgetEntry struct {
	data ui.WidgetData
	exp  time.Time
}

type widgetCache struct {
	mu sync.Mutex
	m  map[string]widgetEntry
}

func (c *widgetCache) get(k string, now time.Time) (ui.WidgetData, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok || now.After(e.exp) {
		return ui.WidgetData{}, false
	}
	return e.data, true
}

func (c *widgetCache) put(k string, d ui.WidgetData, exp time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]widgetEntry{}
	}
	if len(c.m) > 2000 {
		now := time.Now()
		for key, e := range c.m {
			if now.After(e.exp) {
				delete(c.m, key)
			}
		}
	}
	c.m[k] = widgetEntry{data: d, exp: exp}
}

func (p *Panel) now() time.Time {
	if p.clock != nil {
		return p.clock().In(p.tz)
	}
	return time.Now().In(p.tz)
}

// visibleMetrics are the metrics of ms the subject in ctx may see.
func (p *Panel) visibleMetrics(ctx context.Context, ms []*Metric) []*Metric {
	var out []*Metric
	for _, m := range ms {
		if m.can == "" || p.can(ctx, m.can) {
			out = append(out, m)
		}
	}
	return out
}

// widgets computes ms concurrently for the range keyed rangeKey, each under
// its own budget: a failing, slow, or panicking widget shows an error card
// and leaves the others alone.
func (p *Panel) computeWidgets(ctx context.Context, ms []*Metric, rangeKey string) []ui.WidgetData {
	out := make([]ui.WidgetData, len(ms))
	var wg sync.WaitGroup
	for i, m := range ms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = p.widget(ctx, m, rangeKey)
		}()
	}
	wg.Wait()
	return out
}

func (p *Panel) widget(ctx context.Context, m *Metric, rangeKey string) (d ui.WidgetData) {
	now := p.now()
	def := m.rangeDef(rangeKey)
	s, _ := rbac.SubjectFrom(ctx)
	roles := slices.Clone(s.Roles)
	slices.Sort(roles)
	ck := p.id + "\x00" + m.key + "\x00" + def.Key + "\x00" + strings.Join(roles, ",")
	if m.refresh > 0 {
		if d, ok := p.widgetCache.get(ck, now); ok {
			return d
		}
	}
	defer func() {
		if rec := recover(); rec != nil {
			slog.ErrorContext(ctx, "admin: widget panicked", "panel", p.id, "widget", m.key, "panic", rec)
			d = widgetFailed(m)
		}
	}()
	wctx, cancel := context.WithTimeout(ctx, widgetBudget)
	defer cancel()
	d, err := p.computeWidget(wctx, m, def.Resolve(now))
	if err != nil {
		slog.ErrorContext(ctx, "admin: widget failed", "panel", p.id, "widget", m.key, "err", err)
		return widgetFailed(m)
	}
	if m.refresh > 0 {
		p.widgetCache.put(ck, d, now.Add(m.refresh))
	}
	return d
}

func widgetFailed(m *Metric) ui.WidgetData {
	d := m.base()
	d.Error = "This widget could not load."
	return d
}

func (m *Metric) base() ui.WidgetData {
	d := ui.WidgetData{Key: m.key, Kind: string(m.kind), Title: m.label, Note: m.help, Width: m.width, Href: m.link, LinkLabel: m.linkLabel}
	if m.lowerBetter {
		d.Badge = "Lower is better"
	}
	return d
}

func (p *Panel) computeWidget(ctx context.Context, m *Metric, r Range) (ui.WidgetData, error) {
	type result struct {
		d   ui.WidgetData
		err error
	}
	ch := make(chan result, 1)
	go func() {
		defer func() {
			if rec := recover(); rec != nil {
				ch <- result{err: fmt.Errorf("panic: %v", rec)}
			}
		}()
		d, err := m.compute(ctx, r, p.tz)
		ch <- result{d, err}
	}()
	select {
	case res := <-ch:
		return res.d, res.err
	case <-ctx.Done():
		return ui.WidgetData{}, ctx.Err()
	}
}

func (m *Metric) compute(ctx context.Context, r Range, loc *time.Location) (ui.WidgetData, error) {
	d := m.base()
	switch m.kind {
	case kindValue:
		v, err := m.value(ctx, r)
		if err != nil {
			return d, err
		}
		d.Value = m.format(v.Current)
		d.Compare = "vs. " + m.format(v.Previous)
		d.Delta, d.DeltaTone, d.DeltaIcon = deltaOf(v, m.lowerBetter)
	case kindTrend:
		pts, err := m.trend(ctx, r)
		if err != nil {
			return d, err
		}
		pts = m.bucket.fill(r, pts, loc)
		var total int64
		for _, pt := range pts {
			total += pt.Value
			d.Data = append(d.Data, ui.DataRow{Label: m.bucket.label(pt.At), Value: m.format(pt.Value)})
		}
		if len(pts) > 0 && d.Note == "" {
			adj := m.bucket.adjective()
			d.Note = strings.ToUpper(adj[:1]) + adj[1:] + " avg " + m.format(total/int64(len(pts)))
		}
		d.Chart = crest.RawString(trendSVG(m, pts))
	case kindPartition:
		parts, err := m.part(ctx, r)
		if err != nil {
			return d, err
		}
		parts = partitionSlices(parts)
		var total int64
		for _, s := range parts {
			total += s.Value
		}
		for i, s := range parts {
			d.Legend = append(d.Legend, ui.LegendItem{Label: s.Label, Value: m.format(s.Value), Share: shareOf(s.Value, total), Class: sliceClass(s, i)})
			d.Data = append(d.Data, ui.DataRow{Label: s.Label, Value: m.format(s.Value)})
		}
		if total > 0 {
			d.Chart = crest.RawString(partitionSVG(m, parts, total))
		} else {
			d.Data = nil
		}
	case kindTable:
		cols, rows, err := m.table(ctx)
		if err != nil {
			return d, err
		}
		d.Columns, d.Rows = cols, rows
	}
	return d, nil
}

// deltaOf is the change from Previous in basis points, shown as a
// percentage, with the tone it deserves.
func deltaOf(v ValueResult, lowerBetter bool) (text, tone, icon string) {
	if v.Previous == 0 {
		return "", "", ""
	}
	bp := (v.Current - v.Previous) * 10000 / abs64(v.Previous)
	if bp == 0 {
		return "0.0%", string(Neutral), ""
	}
	up := bp > 0
	text = fmt.Sprintf("%.1f%%", float64(bp)/100)
	if up {
		text = "+" + text
	}
	good := up != lowerBetter
	tone, icon = string(Danger), "trending-down"
	if good {
		tone = string(Success)
	}
	if up {
		icon = "trending-up"
	}
	return text, tone, icon
}

func shareOf(v, total int64) string {
	if total <= 0 {
		return ""
	}
	return fmt.Sprintf("%.1f%%", float64(v)*100/float64(total))
}

// partitionSlices drops empty slices and folds everything past the eighth
// into "Other".
func partitionSlices(in []Slice) []Slice {
	var out []Slice
	for _, s := range in {
		if s.Value > 0 {
			out = append(out, s)
		}
	}
	if len(out) <= maxSlices {
		return out
	}
	slices.SortStableFunc(out, func(a, b Slice) int { return int(b.Value - a.Value) })
	other := Slice{Label: "Other", Tone: Neutral}
	for _, s := range out[maxSlices-1:] {
		other.Value += s.Value
	}
	return append(out[:maxSlices-1:maxSlices-1], other)
}

const maxSlices = 8

func sliceClass(s Slice, i int) string {
	if s.Tone != "" && s.Tone.valid() {
		return "tone-" + string(s.Tone)
	}
	return "series-" + strconv.Itoa(i%6+1)
}

// WidgetOf computes m for a custom page, as the subject of ctx, over the
// metric's range keyed rangeKey or its default. A metric the subject may
// not see comes back with an error and no data.
func WidgetOf(ctx context.Context, m *Metric, rangeKey string) ui.WidgetData {
	ctx = adminContext(ctx)
	p := panelFrom(ctx)
	if p == nil || m == nil {
		return ui.WidgetData{Error: "This widget needs a panel request."}
	}
	if m.can != "" && !p.can(ctx, m.can) {
		d := m.base()
		d.Error = "You cannot see this widget."
		return d
	}
	return p.widget(ctx, m, rangeKey)
}
