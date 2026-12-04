package views

import "github.com/fletchhq/fletch/crest"

// CellView renders one Cell.
type CellView struct {
	C Cell
}

// Prose renders trusted HTML from the panel's Markdown renderer.
type Prose struct {
	Html crest.Component
}

// FieldInput renders one form input.
type FieldInput struct {
	F FormField
}
