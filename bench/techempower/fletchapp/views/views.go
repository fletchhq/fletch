// Package views holds the Crest templates of the Fletch TFB app.
package views

import "github.com/fletchhq/fletch/bench/techempower/tfb"

// Fortunes is rendered by fortunes.crest.
type Fortunes struct {
	Rows []tfb.Fortune
}
