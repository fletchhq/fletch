package main

import "github.com/fletchhq/fletch/crest"

// Panel is a component with a title slot and default children.
type Panel struct {
	Tone     string
	Title    crest.Component
	Children crest.Component
}
