package vips

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
)

// plan must size every op as the pure-Go processor does, or swapping
// processors would change the intrinsic sizes in rendered pages.
func TestPlanMatchesPureGo(t *testing.T) {
	ctx := context.Background()
	pure := images.NewProcessor(images.Limits{})
	for _, src := range [][2]int{{400, 300}, {300, 400}, {37, 91}, {1, 1}} {
		photo := imagestest.Photo(t, "png", src[0], src[1])
		for _, op := range []images.Op{
			{Width: 100, Height: 100, Fit: images.Cover},
			{Width: 50, Height: 200, Fit: images.Cover},
			{Width: 800, Height: 800, Fit: images.Contain},
			{Width: 200, Height: 200, Fit: images.Contain},
			{Width: 800, Height: 800, Fit: images.Within},
			{Width: 100, Fit: images.Within},
			{Height: 150, Fit: images.Within},
			{Width: 33, Fit: images.Cover},
			{Width: 999, Fit: images.Contain},
		} {
			op.Format = images.PNG
			info, err := pure.Process(ctx, bytes.NewReader(photo), op, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			w, h, _ := plan(src[0], src[1], op)
			if w != info.Width || h != info.Height {
				t.Errorf("%dx%d %+v: plan = %dx%d, pure Go = %dx%d", src[0], src[1], op, w, h, info.Width, info.Height)
			}
		}
	}
}

func TestCheckStdlibHeader(t *testing.T) {
	photo := imagestest.Photo(t, "png", 200, 100)
	if err := checkStdlibHeader(photo, 20_000); err != nil {
		t.Errorf("at the limit: %v", err)
	}
	if err := checkStdlibHeader(photo, 19_999); !errors.Is(err, images.ErrTooLarge) {
		t.Errorf("over the limit: err = %v", err)
	}
	if err := checkStdlibHeader([]byte("RIFF....WEBP"), 1); err != nil {
		t.Errorf("a format the standard library cannot read is left to libvips: %v", err)
	}
}

func TestReadLimited(t *testing.T) {
	if b, err := readLimited(strings.NewReader("12345"), 5); err != nil || string(b) != "12345" {
		t.Errorf("at the limit: %q, %v", b, err)
	}
	if _, err := readLimited(strings.NewReader("123456"), 5); !errors.Is(err, images.ErrTooLarge) {
		t.Errorf("over the limit: err = %v", err)
	}
	if b, err := readLimited(strings.NewReader("12345"), math.MaxInt64); err != nil || string(b) != "12345" {
		t.Errorf("MaxInt64 limit: %q, %v", b, err)
	}
}

func TestConfigForOp(t *testing.T) {
	base := newConfig([]Option{WithMaxPixels(1000), WithMaxBytes(500)})
	if got := base.forOp(images.Op{}); got != base {
		t.Errorf("zero op limits changed the config: %+v", got)
	}
	got := base.forOp(images.Op{MaxPixels: 40, MaxBytes: 30})
	if got.maxPixels != 40 || got.maxBytes != 30 {
		t.Errorf("smaller op limits: %+v", got)
	}
	got = base.forOp(images.Op{MaxPixels: 1 << 40, MaxBytes: 1 << 30})
	if got.maxPixels != 1<<40 || got.maxBytes != 1<<30 {
		t.Errorf("larger op limits: %+v", got)
	}
}
