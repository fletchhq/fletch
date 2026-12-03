package mail

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// Component is anything that renders HTML to a writer. A Crest component
// satisfies it structurally, so mail needs no import of crest.
type Component interface {
	Render(ctx context.Context, w io.Writer) error
}

// RenderHTML renders c into a string for Message.HTML.
func RenderHTML(ctx context.Context, c Component) (string, error) {
	if c == nil {
		return "", fmt.Errorf("%w: nil component", ErrInvalidMessage)
	}
	var b strings.Builder
	if err := c.Render(ctx, &b); err != nil {
		return "", fmt.Errorf("mail: render: %w", err)
	}
	return b.String(), nil
}
