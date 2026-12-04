package alpinert_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	alpinert "github.com/fletchhq/fletch/elements/alpine/rt"
)

func render(ctx context.Context, mode string) (string, error) {
	var b strings.Builder
	err := alpinert.Tags(mode).Render(ctx, &b)
	return b.String(), err
}

func TestTagsRendersWhatTheAppInstalled(t *testing.T) {
	var gotMode string
	ctx := alpinert.WithTags(context.Background(), func(_ context.Context, mode string) (string, error) {
		gotMode = mode
		return "<script defer></script>", nil
	})
	got, err := render(ctx, "standard")
	if err != nil || got != "<script defer></script>" || gotMode != "standard" {
		t.Fatalf("got %q, %v, mode %q", got, err, gotMode)
	}

	boom := errors.New("boom")
	ctx = alpinert.WithTags(context.Background(), func(context.Context, string) (string, error) { return "", boom })
	if _, err := render(ctx, ""); !errors.Is(err, boom) {
		t.Fatalf("error not returned: %v", err)
	}
}

func TestTagsWithoutWithAlpineFails(t *testing.T) {
	got, err := render(context.Background(), "")
	if !errors.Is(err, alpinert.ErrNotEnabled) || got != "" {
		t.Fatalf("got %q, %v", got, err)
	}
}
