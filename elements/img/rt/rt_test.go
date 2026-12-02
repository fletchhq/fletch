package rt_test

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/elements/img/rt"
	"github.com/fletchhq/fletch/images"
)

func TestPictureErrors(t *testing.T) {
	c := rt.Picture(images.Static("img/a.png"), rt.Options{Preset: "card"}, "")
	if err := c.Render(context.Background(), io.Discard); !errors.Is(err, rt.ErrNoService) {
		t.Fatalf("no service: err = %v", err)
	}
	svc := images.New(images.WithVariants(images.MemoryVariants()), images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{})))
	if err := c.Render(rt.WithService(context.Background(), svc), io.Discard); !errors.Is(err, images.ErrUnknownPreset) {
		t.Fatalf("unknown preset: err = %v", err)
	}
}
