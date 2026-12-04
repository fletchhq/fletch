package admin

import (
	"context"
	"encoding/xml"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/auth/rbac"
	"github.com/fletchhq/fletch/quiver"
)

var handlerAttr = regexp.MustCompile(`\son[a-z]+\s*=`)

var updateSVG = flag.Bool("update-svg", false, "rewrite testdata/svg from the current renderers")

func goldenSVG(t *testing.T, name, got string) {
	t.Helper()
	path := filepath.Join("testdata", "svg", name+".svg")
	if *updateSVG {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run go test -run TestSVGGolden -update-svg)", err)
	}
	if got+"\n" != string(want) {
		t.Errorf("%s differs from %s:\n%s", name, path, got)
	}
	dec := xml.NewDecoder(strings.NewReader(got))
	for {
		if _, err := dec.Token(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Errorf("%s is not well-formed: %v", name, err)
			}
			break
		}
	}
	for _, want := range []string{`role="img"`, "<title id=", "<desc id=", "aria-label=", "aria-labelledby="} {
		if !strings.Contains(got, want) {
			t.Errorf("%s lacks %s", name, want)
		}
	}
	for _, bad := range []string{"style=", "<script", "javascript:"} {
		if strings.Contains(got, bad) {
			t.Errorf("%s contains %q", name, bad)
		}
	}
	if handlerAttr.MatchString(got) {
		t.Errorf("%s has an event handler attribute", name)
	}
}

func TestSVGGolden(t *testing.T) {
	day := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	var pts []Point
	for i, v := range []int64{420000, 510000, 380000, 0, 612000, 700000, 655000} {
		pts = append(pts, Point{At: day.AddDate(0, 0, i), Value: v})
	}
	rev := TrendMetric("revenue", "Revenue", nil).Format(FormatMoney("USD"))
	goldenSVG(t, "trend-line", trendSVG(rev, pts))
	goldenSVG(t, "trend-bars", trendSVG(TrendMetric("orders", "Orders <per> day", nil).Bars(), []Point{{day, 12}, {day.AddDate(0, 0, 1), 30}, {day.AddDate(0, 0, 2), 7}}))
	goldenSVG(t, "trend-empty", trendSVG(TrendMetric("none", "None", nil), nil))

	parts := []Slice{{Label: "Fulfilled", Value: 918}, {Label: "Pending payment", Value: 186}, {Label: "Refunded", Value: 79}, {Label: "Unfulfilled", Value: 37, Tone: Warning}}
	goldenSVG(t, "donut", partitionSVG(PartitionMetric("status", "Orders by status", nil), parts, 1220))
	goldenSVG(t, "stacked", partitionSVG(PartitionMetric("status", "Orders by status", nil).Stacked(), parts, 1220))
}

func TestNiceCeilAndAxisLabels(t *testing.T) {
	for in, want := range map[int64]int64{0: 1, 1: 1, 7: 10, 12: 20, 23: 25, 48: 50, 51: 100, 700000: 1000000, 650000: 1000000, 249: 250} {
		if got := niceCeil(in); got != want {
			t.Errorf("niceCeil(%d) = %d, want %d", in, got, want)
		}
	}
	if got := axisLabel(FormatMoney("USD"), 350000); got != "$3,500" {
		t.Errorf("axis label %q", got)
	}
	if got := axisLabel(FormatMoney("USD"), 350050); got != "$3,500.50" {
		t.Errorf("axis label %q", got)
	}
}

func TestRangesResolveInPanelTime(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	now := time.Date(2026, 12, 4, 0, 30, 0, 0, ny)
	r := Days(30).Resolve(now)
	if !r.From.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, ny)) || !r.To.Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, ny)) {
		t.Errorf("30d = %v .. %v", r.From, r.To)
	}
	prev := r.Previous()
	if !prev.To.Equal(r.From) || prev.To.Sub(prev.From) != r.To.Sub(r.From) {
		t.Errorf("previous = %v .. %v", prev.From, prev.To)
	}
	if q := QuarterToDate.Resolve(now); q.From.Month() != time.October || q.From.Day() != 1 {
		t.Errorf("QTD from %v", q.From)
	}
	if y := YearToDate.Resolve(now); y.From.Year() != 2026 || y.From.YearDay() != 1 {
		t.Errorf("YTD from %v", y.From)
	}
	if m := MonthToDate.Resolve(now); m.From.Day() != 1 || m.From.Month() != time.December {
		t.Errorf("MTD from %v", m.From)
	}
	if d := Today.Resolve(now); d.To.Sub(d.From) != 24*time.Hour {
		t.Errorf("today = %v", d)
	}

	pts := Day.fill(Days(3).Resolve(now), []Point{{At: time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC), Value: 5}, {At: time.Date(2026, 12, 3, 12, 0, 0, 0, ny), Value: 2}, {At: time.Date(2026, 12, 3, 13, 0, 0, 0, ny), Value: 1}}, ny)
	if len(pts) != 3 || pts[0].Value != 0 || pts[1].Value != 8 || pts[2].Value != 0 || pts[1].At.Day() != 3 {
		t.Errorf("filled %v", pts)
	}
	weeks := Week.buckets(Range{From: time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC), To: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)})
	if weeks[0].Weekday() != time.Monday {
		t.Errorf("weeks start on %v", weeks[0].Weekday())
	}
}

func TestDeltaTones(t *testing.T) {
	for _, c := range []struct {
		v                ValueResult
		lower            bool
		text, tone, icon string
	}{
		{ValueResult{110, 100}, false, "+10.0%", "success", "trending-up"},
		{ValueResult{90, 100}, false, "-10.0%", "danger", "trending-down"},
		{ValueResult{37, 42}, true, "-11.9%", "success", "trending-down"},
		{ValueResult{50, 42}, true, "+19.0%", "danger", "trending-up"},
		{ValueResult{5, 0}, false, "", "", ""},
		{ValueResult{100, 100}, false, "0.0%", "neutral", ""},
	} {
		text, tone, icon := deltaOf(c.v, c.lower)
		if text != c.text || tone != c.tone || icon != c.icon {
			t.Errorf("deltaOf(%v, %v) = %q %q %q", c.v, c.lower, text, tone, icon)
		}
	}
}

func TestPartitionFoldsTheTailIntoOther(t *testing.T) {
	var in []Slice
	for i := range 11 {
		in = append(in, Slice{Label: string(rune('a' + i)), Value: int64(100 - i)})
	}
	in = append(in, Slice{Label: "zero"})
	out := partitionSlices(in)
	if len(out) != maxSlices || out[len(out)-1].Label != "Other" || out[len(out)-1].Value != 93+92+91+90 {
		t.Errorf("partition = %v", out)
	}
}

func TestSearchRateLimiter(t *testing.T) {
	var l rateLimiter
	now := time.Now()
	allowed := 0
	for range 25 {
		if l.allow("vera", searchPerSecond, now) {
			allowed++
		}
	}
	if allowed != searchPerSecond {
		t.Errorf("a burst of 25 allowed %d", allowed)
	}
	if !l.allow("otto", searchPerSecond, now) {
		t.Error("one subject's burst limited another")
	}
	if !l.allow("vera", searchPerSecond, now.Add(200*time.Millisecond)) {
		t.Error("the bucket did not refill")
	}
}

func TestWidgetBudgetAndCache(t *testing.T) {
	pol, _ := rbac.NewPolicy(rbac.Role{Name: "a", Permissions: []rbac.Permission{"*"}})
	p := New("admin", WithPolicy(pol))
	ctx := rbac.WithSubject(context.Background(), rbac.Subject{ID: "u", Roles: []string{"a"}})
	calls := 0
	m := ValueMetric("calls", "Calls", func(context.Context, Range) (ValueResult, error) {
		calls++
		return ValueResult{Current: int64(calls)}, nil
	})
	if a, b := p.widget(ctx, m, ""), p.widget(ctx, m, ""); a.Value != "1" || b.Value != "1" || calls != 1 {
		t.Errorf("cached widget recomputed: %q %q after %d calls", a.Value, b.Value, calls)
	}
	if d := p.widget(ctx, m, "90d"); d.Value != "2" {
		t.Errorf("another range reused the cache: %q", d.Value)
	}
	slow := ValueMetric("slow", "Slow", func(ctx context.Context, _ Range) (ValueResult, error) {
		<-ctx.Done()
		time.Sleep(10 * time.Millisecond)
		return ValueResult{Current: 1}, nil
	}).Refresh(0)
	start := time.Now()
	ws := p.computeWidgets(ctx, []*Metric{slow, m}, "")
	if ws[0].Error == "" || ws[1].Error != "" || time.Since(start) > widgetBudget+time.Second {
		t.Errorf("slow widget: %+v in %v", ws, time.Since(start))
	}
}

type pingJob struct{}

func (pingJob) Kind() string { return "ping" }

func TestQueuedJobMustMatchItsJobKind(t *testing.T) {
	a := Action[struct{}, int64, struct{}]("touch", "Touch").JobKind("pong").
		Queue(func(context.Context, []int64, struct{}, RunInfo) (quiver.JobArgs, error) { return pingJob{}, nil })
	in := struct{}{}
	if _, err := a.enqueue(context.Background(), []int64{1}, &in, RunInfo{}); err == nil || !strings.Contains(err.Error(), `queued a "ping" job, but declares JobKind "pong"`) {
		t.Fatalf("a job of another kind was accepted: %v", err)
	}
	if args, err := a.JobKind("ping").enqueue(context.Background(), []int64{1}, &in, RunInfo{}); err != nil || args.Kind() != "ping" {
		t.Fatalf("matching kind: %v %v", args, err)
	}
}
