// Package views holds the Crest templates of the Fletch TFB app.
package views

import "fletch.page/bench/techempower/tfb"

// Fortunes is rendered by fortunes.crest.
type Fortunes struct {
	Rows []tfb.Fortune
}
