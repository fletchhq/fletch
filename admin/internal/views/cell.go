package views

import "github.com/fletchhq/fletch/crest"

// CellView renders one Cell.
type CellView struct {
	C Cell
}

// Prose renders trusted HTML from the panel's Markdown renderer.
type Prose struct {
	// Crest binds the template prop html to this field by capitalizing its
	// first letter, so it cannot be spelled HTML.
	Html crest.Component //nolint:staticcheck // ST1003: see above
}

// FieldInput renders one form input.
type FieldInput struct {
	F FormField
}

// ComboBox renders a searchable picker.
type ComboBox struct {
	C  Combo
	ID string
}

// DropZone renders a File or Image uploader.
type DropZone struct {
	F FormField
}

// DataTable renders the table of an index or a relation manager. Ev is the
// event prefix, "index" or "rel".
type DataTable struct {
	D      IndexData
	Ev     string
	Detach bool
}

// RelationManager renders a record's relation managers.
type RelationManager struct {
	R RelationView
}

// FilterBar renders an index's lenses, filters, saved views, and columns.
type FilterBar struct {
	D IndexData
}

// ActionDialog renders an action's dialog.
type ActionDialog struct {
	M ActionModal
}

// RunTray renders the runs a view watches.
type RunTray struct {
	Runs []RunItem
}
