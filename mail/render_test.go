package mail

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
)

type okComponent struct{ body string }

func (c okComponent) Render(_ context.Context, w io.Writer) error {
	_, err := io.WriteString(w, c.body)
	return err
}

type failComponent struct{ err error }

func (c failComponent) Render(_ context.Context, w io.Writer) error {
	_, _ = io.WriteString(w, "partial")
	return c.err
}

type ctxComponent struct{}

type ctxKey struct{}

func (ctxComponent) Render(ctx context.Context, w io.Writer) error {
	_, err := io.WriteString(w, ctx.Value(ctxKey{}).(string))
	return err
}

func TestRenderHTML(t *testing.T) {
	got, err := RenderHTML(context.Background(), okComponent{"<p>hi</p>"})
	if err != nil || got != "<p>hi</p>" {
		t.Fatalf("RenderHTML = %q, %v", got, err)
	}
}

func TestRenderHTMLPassesContext(t *testing.T) {
	ctx := context.WithValue(context.Background(), ctxKey{}, "from ctx")
	if got, err := RenderHTML(ctx, ctxComponent{}); err != nil || got != "from ctx" {
		t.Fatalf("RenderHTML = %q, %v", got, err)
	}
}

func TestRenderHTMLNil(t *testing.T) {
	_, err := RenderHTML(context.Background(), nil)
	if !errors.Is(err, ErrInvalidMessage) {
		t.Fatalf("err = %v, want ErrInvalidMessage", err)
	}
}

func TestRenderHTMLPropagatesError(t *testing.T) {
	boom := errors.New("boom")
	got, err := RenderHTML(context.Background(), failComponent{boom})
	if !errors.Is(err, boom) || got != "" {
		t.Fatalf("RenderHTML = %q, %v", got, err)
	}
	if !strings.HasPrefix(err.Error(), "mail:") {
		t.Errorf("error %q lacks the mail: prefix", err)
	}
}

func TestRenderHTMLEmpty(t *testing.T) {
	if got, err := RenderHTML(context.Background(), okComponent{}); err != nil || got != "" {
		t.Fatalf("RenderHTML = %q, %v", got, err)
	}
}

func TestRenderHTMLIntoMessage(t *testing.T) {
	html, err := RenderHTML(context.Background(), okComponent{"<b>x</b>"})
	if err != nil {
		t.Fatal(err)
	}
	m := Message{From: "a@example.com", To: []string{"b@example.com"}, HTML: html}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
}
