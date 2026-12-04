// Package ui holds the Crest components admin views are made of, for custom
// admin pages. Use them inside a panel: they rely on its stylesheet, icon
// sprite, and Alpine components.
//
// In a .crest file, import the package and use qualified tags:
//
//	<ui.Card Title="Revenue"><ui.Stat Label="Today" Value={v.Today} /></ui.Card>
package ui

import "github.com/fletchhq/fletch/crest"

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
