// Package views holds the admin's Crest templates and the plain data they
// render. The admin package builds the data; nothing here reads a resource.
package views

import (
	"encoding/json"
	"html"
	"html/template"

	"github.com/fletchhq/fletch/admin/ui"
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
	PaletteURL   string
	CSRF         string
	// Impersonator, when set, is the real user behind this impersonated
	// request; Impersonated is the user they act as. ExitURL posts to end it.
	Impersonator          string
	Impersonated          string
	ImpersonationExitURL  string
	ImpersonationExitCSRF string
	Logo                  crest.Component
	Alpine                crest.Component
	Sprite                crest.Component
	Children              crest.Component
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
	Modal   ActionModal
	Runs    []RunItem
	Cards   []ui.WidgetData
}

// IndexData is what the table shows.
type IndexData struct {
	Title, Singular   string
	Total             string
	CreateURL         string
	CreateLabel       string
	ExportURL         string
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
	Filters           []FilterControl
	ActiveFilters     int
	Lenses            []LensTab
	Views             []SavedViewItem
	ViewName          string
	CanShareViews     bool
	ColumnChoices     []ColumnChoice
	Selectable        bool
	AllOnPage         bool
	SelectedCount     int
	SelectedText      string
	AllMatching       bool
	CanSelectAll      bool
	BulkActions       []ActionButton
	RowActions        bool
	// RowEdit and RowDelete offer Edit and Delete on each row of a
	// relation manager.
	RowEdit, RowDelete bool
}

// FilterControl is one filter of the filter bar.
type FilterControl struct {
	Key, Label string
	Input      string
	Multiple   bool
	Active     bool
	Summary    string
	Value      string
	From, To   string
	Options    []FormOption
}

// LensTab is one lens above the table; the first is "All".
type LensTab struct {
	Key, Label string
	Active     bool
}

// SavedViewItem is one saved view in the views menu.
type SavedViewItem struct {
	ID, Name     string
	Shared, Mine bool
	Active       bool
}

// ColumnChoice is one column of the column toggle.
type ColumnChoice struct {
	Key, Label string
	On         bool
}

// ActionModal is the dialog of a row or bulk action.
type ActionModal struct {
	Open        bool
	Key         string
	Resource    string
	Run         string
	Title       string
	Body        string
	Targets     string
	Submit      string
	Destructive bool
	Queued      bool
	Error       string
	Fields      []FormField
}

// RunItem is one action run in the run tray.
type RunItem struct {
	ID, Label string
	State     string
	StateText string
	Note      string
	Done      int
	Total     int
	Active    bool
	Failed    bool
}

// RelationTab is one relation manager tab of a detail view.
type RelationTab struct {
	Key, Label string
	Count      string
	Active     bool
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
	Selected bool
	Actions  []ActionButton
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

// DetailBackend serves a DetailPage.
type DetailBackend interface {
	MountDetail(c *live.Ctx, v *DetailPage) error
	DetailEvent(c *live.Ctx, v *DetailPage, name string, payload json.RawMessage) error
}

// DetailPage is the Live detail view of one record with its relation
// managers, action dialog, and run tray.
type DetailPage struct {
	Backend DetailBackend
	State   any
	Data    Detail
	R       RelationView
	Modal   ActionModal
	Runs    []RunItem
}

// RelationView is a record's relation managers: the tabs, the active
// manager, and the child form or delete confirmation open over it.
type RelationView struct {
	Tabs   []RelationTab
	Rel    IndexData
	On     bool
	Note   string
	Attach Combo
	Form   RelForm
	Delete RelDelete
}

// RelForm is a child's create or edit form in a modal.
type RelForm struct {
	Open bool
	Data FormData
}

// RelDelete asks to confirm deleting a child.
type RelDelete struct {
	ID, Title, Singular string
}

func (v *DetailPage) Mount(c *live.Ctx) error { return v.Backend.MountDetail(c, v) }

func (v *DetailPage) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	return v.Backend.DetailEvent(c, v, name, payload)
}

func (v *DetailPage) Head() template.HTML {
	return template.HTML("<title>" + html.EscapeString(v.Data.Title) + "</title>")
}

// Combo is a searchable picker: a BelongsTo field, a BelongsToMany attach
// box, or an action input.
type Combo struct {
	Search   string
	Pick     string
	Field    string
	Label    string
	Value    string
	Text     string
	Results  []ComboItem
	Query    string
	Disabled bool
}

// ComboItem is one search result of a Combo.
type ComboItem struct {
	ID, Title, Subtitle string
	Selected            bool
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
	Pages           []Crumb
	Fields          []DetailField
}

// ActionButton runs an action: a CSRF-protected POST to URL, or a Live
// event that opens its dialog when Key is set.
type ActionButton struct {
	Label, URL  string
	Key         string
	Resource    string
	Row         string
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
	R       RelationView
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
	Combo              Combo
	Upload             UploadBox
}

// UploadBox is the dropzone of a File or Image field.
type UploadBox struct {
	Accept   string
	Hint     string
	Image    bool
	FileName string
	Preview  string
	Busy     bool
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

// DashboardBackend serves a DashboardPage.
type DashboardBackend interface {
	MountDashboard(c *live.Ctx, v *DashboardPage) error
	DashboardEvent(c *live.Ctx, v *DashboardPage, name string, payload json.RawMessage) error
}

// DashboardPage is the panel's Live overview: its widgets under a range
// selector, or links to its resources when it has no widgets.
type DashboardPage struct {
	Backend DashboardBackend
	State   any
	Data    Dashboard
	Ranges  []RangeTab
	Period  string
	Widgets []ui.WidgetData
}

// RangeTab is one period of the dashboard's range selector.
type RangeTab struct {
	Key, Label string
	Active     bool
}

func (v *DashboardPage) Mount(c *live.Ctx) error { return v.Backend.MountDashboard(c, v) }

func (v *DashboardPage) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	return v.Backend.DashboardEvent(c, v, name, payload)
}

func (v *DashboardPage) Head() template.HTML {
	return template.HTML("<title>" + html.EscapeString(v.Data.Heading) + "</title>")
}

// PaletteBackend serves a Palette.
type PaletteBackend interface {
	MountPalette(c *live.Ctx, v *Palette) error
	PaletteEvent(c *live.Ctx, v *Palette, name string, payload json.RawMessage) error
}

// Palette is the Cmd+K search dialog, a Live root embedded in the shell.
type Palette struct {
	Backend PaletteBackend
	State   any
	Data    PaletteData
}

// PaletteData is what the palette shows for a query.
type PaletteData struct {
	Query  string
	Note   string
	Empty  bool
	Groups []PaletteGroup
}

// PaletteGroup is the results of one resource, or the matching pages.
type PaletteGroup struct {
	Key, Label string
	Items      []PaletteItem
}

// PaletteItem is one result.
type PaletteItem struct {
	Title, Subtitle string
	Href, Icon      string
}

func (v *Palette) Mount(c *live.Ctx) error { return v.Backend.MountPalette(c, v) }

func (v *Palette) HandleEvent(c *live.Ctx, name string, payload json.RawMessage) error {
	return v.Backend.PaletteEvent(c, v, name, payload)
}
