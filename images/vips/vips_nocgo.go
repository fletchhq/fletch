//go:build !cgo

package vips

import "fletch.page/images"

// New returns ErrCGOUnavailable: this build has no cgo.
func New(...Option) (images.Processor, error) { return nil, ErrCGOUnavailable }
