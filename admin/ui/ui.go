// Package ui holds the Crest components admin views are made of, for custom
// admin pages. Use them inside a panel: they rely on its stylesheet, icon
// sprite, and Alpine components.
//
// In a .crest file, import the package and use qualified tags:
//
//	<ui.Card Title="Revenue"><ui.Stat Label="Today" Value={v.Today} /></ui.Card>
package ui

import (
	"strconv"
	"strings"

	"github.com/fletchhq/fletch/crest"
)

// Card is a raised panel with an optional uppercase title and actions.
type Card struct {
	Title    string
	Actions  crest.Component
	Children crest.Component
}

// Column is one header cell of a Table. Numeric right-aligns it.
type Column struct {
	Label   string
	Numeric bool
}

// Table is a data table in a card. Children are the <tr> rows.
type Table struct {
	Columns   []Column
	Empty     string
	EmptyIcon string
	Rows      int
	Children  crest.Component
}

// Button is a button, or a link styled as one when Href is set. Variant is
// "", "primary", "danger", or "dashed"; Icon names a sprite symbol, such as
// "plus".
type Button struct {
	Label    string
	Href     string
	Type     string
	Variant  string
	Icon     string
	Small    bool
	Disabled bool
}

// Field is a labeled form control. Children are the control itself; Error
// and Help are shown under it.
type Field struct {
	Label    string
	For      string
	Help     string
	Error    string
	Required bool
	Children crest.Component
}

// Badge is a status pill. Tone is neutral, info, success, warning, or danger.
type Badge struct {
	Text string
	Tone string
}

// Dialog is a modal opened by its trigger button. Children are the body;
// Footer holds its buttons, and any button with x-on:click="hide" closes it.
type Dialog struct {
	Title    string
	Trigger  string
	Footer   crest.Component
	Children crest.Component
}

// Toast is a short status message. Tone is success, info, warning, or danger.
type Toast struct {
	Text string
	Tone string
}

// Pagination is a pager with previous and next links.
type Pagination struct {
	Page     int
	Pages    int
	PrevHref string
	NextHref string
}

// EmptyState fills a card that has nothing to show.
type EmptyState struct {
	Icon     string
	Text     string
	Children crest.Component
}

// Stat is a labeled figure, such as a dashboard metric. Delta is shown with
// Tone, such as "+4.2%" in success.
type Stat struct {
	Label string
	Value string
	Delta string
	Tone  string
}

func icon(name, fallback string) string {
	if name == "" {
		name = fallback
	}
	return "#i-" + name
}

func tone(t string) string {
	switch t {
	case "info", "success", "warning", "danger":
		return "tone-" + t
	}
	return "tone-neutral"
}

func (b Button) class() string {
	c := "btn"
	switch b.Variant {
	case "primary", "danger", "dashed":
		c += " btn-" + b.Variant
	}
	if b.Small {
		c += " btn-sm"
	}
	return c
}

func (b Button) kind() string {
	if b.Type == "" {
		return "button"
	}
	return b.Type
}

// Widget renders one dashboard widget: a figure, a chart, or a table, in a
// card. Fill Data with admin.WidgetOf on a custom page.
type Widget struct {
	Data WidgetData
}

// WidgetData is what a Widget shows. Kind is value, trend, partition, or
// table; Error replaces the body when the widget failed to load.
type WidgetData struct {
	Key       string
	Kind      string
	Title     string
	Note      string
	Badge     string
	Width     int
	Href      string
	LinkLabel string
	Value     string
	Delta     string
	DeltaTone string
	DeltaIcon string
	Compare   string
	Chart     crest.Component
	Legend    []LegendItem
	Columns   []Column
	Rows      []WidgetRow
	Data      []DataRow
	Empty     string
	Error     string
}

// LegendItem is one series of a partition chart. Class picks its color,
// such as "series-1" or "tone-warning".
type LegendItem struct {
	Label, Value, Share, Class string
}

// WidgetRow is one row of a table widget.
type WidgetRow struct {
	Cells []WidgetCell
}

// WidgetCell is one cell of a table widget, linked when Href is set.
type WidgetCell struct {
	Text    string
	Href    string
	Numeric bool
}

// DataRow is one labeled value of a chart's data table, which screen
// readers and the "Show data" disclosure read.
type DataRow struct {
	Label, Value string
}

// Chart holds a rendered SVG chart.
type Chart struct {
	Body crest.Component
}

func (w Widget) class() string {
	c := "card widget widget-" + w.Data.Kind
	if n := w.Data.Width; n >= 1 && n <= 4 {
		c += " span-" + strconv.Itoa(n)
	}
	return c
}

func (w Widget) headID() string { return "w-" + w.Data.Key + "-title" }

func (w Widget) linkLabel() string {
	if w.Data.LinkLabel != "" {
		return w.Data.LinkLabel
	}
	return "View all"
}

func (w Widget) deltaClass() string { return "widget-delta mono " + tone(w.Data.DeltaTone) }

// Sparkline is a small line chart of Points, oldest first.
type Sparkline struct {
	Label  string
	Points []int64
	Tone   string
}

const sparkW, sparkH = 120, 28

func (s Sparkline) class() string { return "sparkline " + tone(s.Tone) }

// points maps the values into the sparkline's viewBox, keeping a 2px
// margin so the stroke is never clipped.
func (s Sparkline) points() string {
	if len(s.Points) == 0 {
		return ""
	}
	lo, hi := s.Points[0], s.Points[0]
	for _, v := range s.Points {
		lo, hi = min(lo, v), max(hi, v)
	}
	var b strings.Builder
	for i, v := range s.Points {
		x := float64(sparkW) / 2
		if len(s.Points) > 1 {
			x = float64(i) * sparkW / float64(len(s.Points)-1)
		}
		y := float64(sparkH) / 2
		if hi > lo {
			y = 2 + (sparkH-4)*(1-float64(v-lo)/float64(hi-lo))
		}
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(strconv.FormatFloat(x, 'f', 1, 64) + "," + strconv.FormatFloat(y, 'f', 1, 64))
	}
	return b.String()
}

// Progress is a labeled progress bar. Max 0 shows a busy bar.
type Progress struct {
	Label string
	Value int
	Max   int
	Note  string
	Tone  string
}

func (p Progress) class() string { return "progress-field " + tone(p.Tone) }

func (p Progress) percent() string {
	if p.Max <= 0 {
		return ""
	}
	v := min(max(p.Value, 0), p.Max)
	return strconv.Itoa(v*100/p.Max) + "%"
}
