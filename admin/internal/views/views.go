// Package views holds the admin's Crest templates and the plain data they
// render. The admin package builds the data; nothing here reads a resource.
package views

import (
	"encoding/json"
	"html"
	"html/template"

	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/live"
)

// Cell is one displayed value. Kind picks the markup: text, pre, mono,
// num, money, bool, badge, chips, date, json, kv, html, or null.
type Cell struct {
	Kind  string
	Text  string
	Tone  string
	Title string
	Href  string
	True  bool
	Items []string
	Pairs []Pair
	HTML  crest.Component
}

// Pair is one row of a key-value cell.
type Pair struct{ Key, Value string }

// Shell is the page chrome around every admin view.
type Shell struct {
	Title        string
	PanelID      string
	Theme        string
	Density      string
	BrandName    string
	BrandSub     string
	BrandInitial string
	LogoURL      string
	HomeURL      string
	Favicon      string
	Stylesheets  []string
	Script       string
	Nonce        string
	Nav          []NavGroup
	Crumbs       []Crumb
	UserName     string
	UserInitials string
	UserRole     string
	Notice       string
	Logo         crest.Component
	Alpine       crest.Component
	Sprite       crest.Component
	Children     crest.Component
}

// NavGroup is a labeled section of the sidebar.
type NavGroup struct {
	Label string
	Items []NavItem
}

// NavItem is one sidebar link.
type NavItem struct {
	Label, Href, Icon string
	Active            bool
	Badge, BadgeTone  string
}

// Crumb is one breadcrumb; the last has no Href.
type Crumb struct{ Label, Href string }

// Dashboard is the panel's home page.
type Dashboard struct {
	Heading string
	Lead    string
	Cards   []DashCard
}

// DashCard links to one resource.
type DashCard struct{ Label, Href, Icon, Description string }

// IndexBackend serves an IndexPage.
type IndexBackend interface {
	MountIndex(c *live.Ctx, v *IndexPage) error
	IndexEvent(c *live.Ctx, v *IndexPage, name string, payload json.RawMessage) error
}

// IndexPage is the Live table of one resource.
type IndexPage struct {
	Backend IndexBackend
	State   any
	Data    IndexData
}

// IndexData is what the table shows.
type IndexData struct {
	Title, Singular   string
	Total             string
	CreateURL         string
	CreateLabel       string
	Search            string
	SearchPlaceholder string
	Searchable        bool
	Columns           []Column
	Rows              []Row
	EmptyText         string
	Error             string
	Page, Pages       int
	HasPrev, HasNext  bool
	RangeText         string
	PageText          string
	PerPage           []PerChoice
}

// Column is one table header.
type Column struct {
	Key, Label string
	Sortable   bool
	Dir        string
	Order      string
	Numeric    bool
}

// Row is one table row.
type Row struct {
	ID, Href string
	Cells    []Cell
}

// PerChoice is one rows-per-page option.
type PerChoice struct {
	N        int
	Selected bool
}

func (v *IndexPage) Mount(c *live.Ctx) error { return v.Backend.MountIndex(c, v) }

func (v *IndexPage) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	return v.Backend.IndexEvent(c, v, name, payload)
}

func (v *IndexPage) Head() template.HTML {
	return template.HTML("<title>" + html.EscapeString(v.Data.Title) + "</title>")
}

// Detail shows one record.
type Detail struct {
	Title, Subtitle string
	Singular        string
	BackHref        string
	BackLabel       string
	EditURL         string
	DeleteURL       string
	CSRF            string
	Actions         []ActionButton
	Fields          []DetailField
}

// ActionButton runs a row action with a CSRF-protected POST.
type ActionButton struct {
	Label, URL  string
	Confirm     string
	Destructive bool
}

// DetailField is one labeled value of a record.
type DetailField struct {
	Label string
	Cell  Cell
	Wide  bool
}

// FormBackend serves a FormPage.
type FormBackend interface {
	MountForm(c *live.Ctx, v *FormPage) error
	FormEvent(c *live.Ctx, v *FormPage, name string, payload json.RawMessage) error
}

// FormPage is the Live create or edit form of one resource.
type FormPage struct {
	Backend FormBackend
	State   any
	Data    FormData
}

// FormData is what the form shows.
type FormData struct {
	Title, Subtitle string
	Singular        string
	CancelURL       string
	SubmitLabel     string
	Error           string
	ReloadURL       string
	Fields          []FormField
}

// FormField is one input.
type FormField struct {
	Name, ID, Label    string
	Help, Placeholder  string
	Kind               string
	Error, Note        string
	Value              string
	Values             []string
	Checked            bool
	Options            []FormOption
	Required, ReadOnly bool
	Display            Cell
	Rows               int
	Step, InputMode    string
	Prefix, Suffix     string
	Dep                bool
	Wide               bool
}

// FormOption is one choice of a select or checkbox list.
type FormOption struct {
	Value, Label       string
	Selected, Disabled bool
}

func (v *FormPage) Mount(c *live.Ctx) error { return v.Backend.MountForm(c, v) }

func (v *FormPage) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	return v.Backend.FormEvent(c, v, name, payload)
}

func (v *FormPage) Head() template.HTML {
	return template.HTML("<title>" + html.EscapeString(v.Data.Title) + "</title>")
}
