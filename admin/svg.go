package admin

import (
	"html"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// The charts are SVG built on the server: a fixed viewBox, presentation
// attributes for geometry, and classes for color, so they render under a
// CSP with no inline style and no script. Every chart is role="img" with a
// <title> and a <desc>; the widget's data table carries the values.

const (
	trendW, trendH         = 640, 200
	trendLeft, trendRight  = 48, 8
	trendTop, trendBottom  = 10, 24
	donutSize, donutR      = 120, 46
	donutStroke            = 18
	stackW, stackH         = 640, 14
	plotW                  = trendW - trendLeft - trendRight
	plotH                  = trendH - trendTop - trendBottom
	maxXLabels             = 3
	partitionDonutMaxSlice = 6
)

func num(f float64) string {
	if f == math.Trunc(f) {
		return strconv.FormatInt(int64(f), 10)
	}
	return strconv.FormatFloat(f, 'f', 2, 64)
}

func esc(s string) string { return html.EscapeString(s) }

// svgOpen starts a chart with its accessible name and description. id
// prefixes the title and desc ids so several charts can share a page.
func svgOpen(b *strings.Builder, class, id, title, desc string, w, h int) {
	b.WriteString(`<svg class="chart ` + class + `" viewBox="0 0 ` + strconv.Itoa(w) + " " + strconv.Itoa(h) + `" role="img" focusable="false"`)
	b.WriteString(` aria-label="` + esc(title) + `" aria-labelledby="` + id + `-t ` + id + `-d">`)
	b.WriteString(`<title id="` + id + `-t">` + esc(title) + `</title><desc id="` + id + `-d">` + esc(desc) + `</desc>`)
}

// niceCeil rounds v up to 1, 2, 2.5, or 5 times a power of ten, so axis
// labels read cleanly.
func niceCeil(v int64) int64 {
	if v <= 0 {
		return 1
	}
	p := int64(1)
	for p*10 <= v {
		p *= 10
	}
	for _, m := range []int64{10, 20, 25, 50} {
		if m*p/10 >= v {
			return m * p / 10
		}
	}
	return 10 * p
}

var zeroCents = regexp.MustCompile(`\.0+$`)

// axisLabel formats an axis value without a run of zero decimals.
func axisLabel(format func(int64) string, v int64) string {
	return zeroCents.ReplaceAllString(format(v), "")
}

func trendSVG(m *Metric, pts []Point) string {
	var b strings.Builder
	var hi int64
	lo := int64(0)
	peak := 0
	for i, p := range pts {
		if p.Value > hi {
			hi, peak = p.Value, i
		}
		lo = min(lo, p.Value)
	}
	top := niceCeil(hi)
	span := float64(top - lo)
	y := func(v int64) float64 { return trendTop + plotH*(1-float64(v-lo)/span) }
	shape := "chart-line"
	if m.bars {
		shape = "chart-bars"
	}
	desc := strconv.Itoa(len(pts)) + " " + m.bucket.adjective() + " values"
	if len(pts) > 0 {
		desc += " from " + m.bucket.label(pts[0].At) + " to " + m.bucket.label(pts[len(pts)-1].At) +
			"; highest " + m.format(pts[peak].Value) + " on " + m.bucket.label(pts[peak].At) + "."
	}
	svgOpen(&b, shape, "w-"+m.key+"-chart", m.label, desc, trendW, trendH)

	b.WriteString(`<g class="grid">`)
	for _, v := range []int64{lo, lo + (top-lo)/2, top} {
		yy := num(y(v))
		b.WriteString(`<line x1="` + strconv.Itoa(trendLeft) + `" x2="` + strconv.Itoa(trendW-trendRight) + `" y1="` + yy + `" y2="` + yy + `"></line>`)
		b.WriteString(`<text class="axis" x="` + strconv.Itoa(trendLeft-6) + `" y="` + yy + `" text-anchor="end" dominant-baseline="middle">` + esc(axisLabel(m.format, v)) + `</text>`)
	}
	b.WriteString(`</g>`)

	n := len(pts)
	step := float64(plotW) / float64(max(n, 1))
	x := func(i int) float64 { return trendLeft + step*float64(i) + step/2 }
	if m.bars {
		bw := math.Max(step*0.7, 1)
		b.WriteString(`<g class="series">`)
		for i, p := range pts {
			yy := y(max(p.Value, lo))
			h := y(lo) - yy
			if p.Value < 0 {
				yy, h = y(0), y(p.Value)-y(0)
			}
			cls := "bar"
			if i == n-1 {
				cls += " is-last"
			}
			b.WriteString(`<rect class="` + cls + `" x="` + num(x(i)-bw/2) + `" y="` + num(yy) + `" width="` + num(bw) + `" height="` + num(math.Max(h, 0)) + `" rx="1.5"></rect>`)
		}
		b.WriteString(`</g>`)
	} else if n > 0 {
		var line strings.Builder
		for i, p := range pts {
			if i == 0 {
				line.WriteString("M")
			} else {
				line.WriteString(" L")
			}
			line.WriteString(num(x(i)) + " " + num(y(p.Value)))
		}
		area := line.String() + " L" + num(x(n-1)) + " " + num(y(lo)) + " L" + num(x(0)) + " " + num(y(lo)) + " Z"
		b.WriteString(`<path class="area" d="` + area + `"></path>`)
		b.WriteString(`<path class="line" d="` + line.String() + `" fill="none" stroke-width="2" stroke-linejoin="round" stroke-linecap="round"></path>`)
		b.WriteString(`<circle class="dot" cx="` + num(x(n-1)) + `" cy="` + num(y(pts[n-1].Value)) + `" r="3"></circle>`)
	}

	b.WriteString(`<g class="axis">`)
	for _, i := range xLabelIndexes(n) {
		anchor := "middle"
		switch {
		case i == 0 && n > 1:
			anchor = "start"
		case i == n-1 && n > 1:
			anchor = "end"
		}
		xx := x(i)
		if anchor == "start" {
			xx = trendLeft
		} else if anchor == "end" {
			xx = trendW - trendRight
		}
		b.WriteString(`<text x="` + num(xx) + `" y="` + strconv.Itoa(trendH-6) + `" text-anchor="` + anchor + `">` + esc(m.bucket.label(pts[i].At)) + `</text>`)
	}
	b.WriteString(`</g></svg>`)
	return b.String()
}

func xLabelIndexes(n int) []int {
	switch {
	case n == 0:
		return nil
	case n <= maxXLabels:
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}
	return []int{0, (n - 1) / 2, n - 1}
}

func partitionSVG(m *Metric, parts []Slice, total int64) string {
	donut := len(parts) <= partitionDonutMaxSlice
	switch m.shape {
	case "donut":
		donut = true
	case "stacked":
		donut = false
	}
	var desc strings.Builder
	for i, s := range parts {
		if i > 0 {
			desc.WriteString("; ")
		}
		desc.WriteString(s.Label + " " + m.format(s.Value) + " (" + shareOf(s.Value, total) + ")")
	}
	var b strings.Builder
	id := "w-" + m.key + "-chart"
	if !donut {
		svgOpen(&b, "chart-stacked", id, m.label, desc.String()+".", stackW, stackH)
		x := 0.0
		for i, s := range parts {
			w := float64(stackW) * float64(s.Value) / float64(total)
			gap := 0.0
			if i < len(parts)-1 {
				gap = 2
			}
			b.WriteString(`<rect class="seg ` + sliceClass(s, i) + `" x="` + num(x) + `" y="0" width="` + num(math.Max(w-gap, 0)) + `" height="` + strconv.Itoa(stackH) + `" rx="2"></rect>`)
			x += w
		}
		b.WriteString(`</svg>`)
		return b.String()
	}
	svgOpen(&b, "chart-donut", id, m.label, desc.String()+".", donutSize, donutSize)
	c := num(donutSize / 2)
	b.WriteString(`<circle class="track" cx="` + c + `" cy="` + c + `" r="` + strconv.Itoa(donutR) + `" fill="none" stroke-width="` + strconv.Itoa(donutStroke) + `"></circle>`)
	b.WriteString(`<g transform="rotate(-90 ` + c + " " + c + `)">`)
	offset := 0.0
	for i, s := range parts {
		share := 100 * float64(s.Value) / float64(total)
		b.WriteString(`<circle class="seg ` + sliceClass(s, i) + `" cx="` + c + `" cy="` + c + `" r="` + strconv.Itoa(donutR) + `" fill="none" stroke-width="` + strconv.Itoa(donutStroke) +
			`" pathLength="100" stroke-dasharray="` + num(share) + " " + num(100-share) + `" stroke-dashoffset="` + num(-offset) + `"></circle>`)
		offset += share
	}
	b.WriteString(`</g><text class="donut-total" x="` + c + `" y="` + c + `" text-anchor="middle" dominant-baseline="middle">` + esc(axisLabel(m.format, total)) + `</text></svg>`)
	return b.String()
}
