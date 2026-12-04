// Package alpinert renders <f:alpine /> at request time. Generated code
// calls Tags; the app installs the bundle's tag renderer in each request's
// context with WithTags (fletch.WithAlpine does this). The package is named
// alpinert so a template can use it beside other elements' runtime
// packages.
package alpinert

import (
	"context"
	"errors"
	"io"
)

// Component is the shape of crest.Component, declared here so this package
// needs nothing from Crest or the alpine module.
type Component interface {
	Render(ctx context.Context, w io.Writer) error
}

// TagsFunc returns the script tags for mode ("" for the app's default,
// "csp", or "standard"), with the nonce of the request in ctx.
type TagsFunc func(ctx context.Context, mode string) (string, error)

type tagsKey struct{}

// WithTags returns a context whose <f:alpine /> elements render with fn.
func WithTags(ctx context.Context, fn TagsFunc) context.Context {
	return context.WithValue(ctx, tagsKey{}, fn)
}

// ErrNotEnabled is returned when <f:alpine /> renders without WithTags in
// the context: the app did not opt in to Alpine.
var ErrNotEnabled = errors.New("alpinert: Alpine is not enabled; add fletch.WithAlpine() to the app")

// Tags returns the component for one <f:alpine mode="..." />.
func Tags(mode string) Component { return tags{mode: mode} }

type tags struct{ mode string }

func (t tags) Render(ctx context.Context, w io.Writer) error {
	fn, _ := ctx.Value(tagsKey{}).(TagsFunc)
	if fn == nil {
		return ErrNotEnabled
	}
	s, err := fn(ctx, t.mode)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, s)
	return err
}
