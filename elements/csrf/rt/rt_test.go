package csrfrt_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	csrfrt "github.com/fletchhq/fletch/elements/csrf/rt"
)

func render(ctx context.Context, name string) (string, error) {
	var b strings.Builder
	err := csrfrt.Field(name).Render(ctx, &b)
	return b.String(), err
}

func TestFieldRendersHiddenInput(t *testing.T) {
	ctx := csrfrt.WithToken(context.Background(), `a"b<c>&`)
	got, err := render(ctx, "_csrf")
	if err != nil {
		t.Fatal(err)
	}
	want := `<input type="hidden" name="_csrf" value="a&#34;b&lt;c&gt;&amp;">`
	if got != want {
		t.Fatalf("got  %s\nwant %s", got, want)
	}
	if got, _ := render(ctx, `x"y`); !strings.Contains(got, `name="x&#34;y"`) {
		t.Fatalf("name not escaped: %s", got)
	}
}

func TestFieldWithoutTokenFails(t *testing.T) {
	got, err := render(context.Background(), "_csrf")
	if !errors.Is(err, csrfrt.ErrNoToken) || got != "" {
		t.Fatalf("got %q, %v", got, err)
	}
}
