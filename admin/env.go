package admin

import (
	"context"
	"time"

	"github.com/fletchhq/fletch/crest"
)

// renderEnv is what formatting a value needs from the panel.
type renderEnv struct {
	tz       *time.Location
	moneyFn  func(int64, string) string
	markdown func(context.Context, string) (crest.Component, error)
	detail   bool
	// fileURL is the panel route that serves a row's File or Image field.
	fileURL func(row any, field string) string
	// thumbs is true when Image fields show thumbnails rendered by the image
	// service, through the fileURL route with ?thumb=1.
	thumbs bool
}

func (e *renderEnv) loc() *time.Location {
	if e == nil || e.tz == nil {
		return time.UTC
	}
	return e.tz
}

func (e *renderEnv) money(v int64, code string) string {
	if e != nil && e.moneyFn != nil {
		return e.moneyFn(v, code)
	}
	return formatMoney(v, code)
}
