// Package csrfrt renders <f:csrf /> at request time. Generated code calls
// Field; the CSRF middleware of the app installs the token in each request's
// context with WithToken (fletch.CSRF does this). The package is named
// csrfrt so a template can use it beside other elements' runtime packages.
package csrfrt

import (
	"context"
	"errors"
	"html"
	"io"
)

// Component is the shape of crest.Component, declared here so this package
// needs nothing from Crest or auth.
type Component interface {
	Render(ctx context.Context, w io.Writer) error
}

type tokenKey struct{}

// WithToken returns a context whose <f:csrf /> elements render token.
func WithToken(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, tokenKey{}, token)
}

// Token returns the token stored by WithToken, or "".
func Token(ctx context.Context) string {
	s, _ := ctx.Value(tokenKey{}).(string)
	return s
}

// ErrNoToken is returned when <f:csrf /> renders without a token in the
// context: the CSRF middleware is not installed on the route.
var ErrNoToken = errors.New("csrfrt: no CSRF token in the context; install the CSRF middleware (fletch.CSRF)")

// DefaultName is the field name of <f:csrf />.
const DefaultName = "_csrf"

// Field returns the component for one <f:csrf />: a hidden input that
// carries the request's token under name.
func Field(name string) Component { return field{name: name} }

type field struct{ name string }

func (f field) Render(ctx context.Context, w io.Writer) error {
	tok := Token(ctx)
	if tok == "" {
		return ErrNoToken
	}
	_, err := io.WriteString(w, `<input type="hidden" name="`+html.EscapeString(f.name)+`" value="`+html.EscapeString(tok)+`">`)
	return err
}
