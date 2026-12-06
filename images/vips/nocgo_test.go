//go:build !cgo

package vips_test

import (
	"errors"
	"testing"

	"fletch.page/images/vips"
)

func TestNewWithoutCGO(t *testing.T) {
	p, err := vips.New(vips.WithMaxPixels(1))
	if !errors.Is(err, vips.ErrCGOUnavailable) || p != nil {
		t.Fatalf("New() = %v, %v; want nil, ErrCGOUnavailable", p, err)
	}
}
