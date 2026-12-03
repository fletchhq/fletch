package variants_test

import (
	"context"
	"errors"
	"runtime"
	"testing"

	"github.com/fletchhq/fletch/storage/variants"
)

func TestFillCropsBeforeScaling(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	e.put(t, "thin.png", pngOf(t, 1, 64))
	res, err := e.svc.Process(ctx, "photos", "thin.png", variants.Transform{Mode: variants.ResizeToFill, Width: 64, Height: 64, Format: variants.FormatPNG})
	if err != nil {
		t.Fatal(err)
	}
	img, _ := e.decode(t, res.Key)
	if b := img.Bounds(); b.Dx() != 64 || b.Dy() != 64 {
		t.Fatalf("fill = %v", b)
	}

	// Scaling the whole 1x4000 source to cover 64x64 would allocate a
	// 64x256000 RGBA image (about 65 MB) before cropping.
	e.put(t, "tall.png", pngOf(t, 1, 4000))
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	res, err = e.svc.Process(ctx, "photos", "tall.png", variants.Transform{Mode: variants.ResizeToFill, Width: 64, Height: 64, Format: variants.FormatPNG})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	if n := after.TotalAlloc - before.TotalAlloc; n > 16<<20 {
		t.Fatalf("fill of a 1x4000 source allocated %d bytes", n)
	}
	img, _ = e.decode(t, res.Key)
	if b := img.Bounds(); b.Dx() != 64 || b.Dy() != 64 {
		t.Fatalf("fill = %v", b)
	}
}

func TestSingleAxisOutputIsBounded(t *testing.T) {
	e := newEnv(t, func(c *variants.Config) { c.MaxOutputDimension = 100 })
	ctx := context.Background()
	e.put(t, "thin.png", pngOf(t, 1, 64))
	e.put(t, "wide.png", pngOf(t, 200, 1))
	for _, c := range []struct {
		key string
		tr  variants.Transform
	}{
		{"thin.png", variants.Transform{Mode: variants.ResizeToFit, Width: 100}},
		{"wide.png", variants.Transform{Mode: variants.ResizeToFit, Height: 1}},
		{"wide.png", variants.Transform{Mode: variants.ResizeToLimit, Height: 1}},
		{"wide.png", variants.Transform{Mode: variants.ResizeToLimit, Height: 50}},
	} {
		if _, err := e.svc.Process(ctx, "photos", c.key, c.tr); !errors.Is(err, variants.ErrInvalidTransform) {
			t.Errorf("%s %v = %v, want ErrInvalidTransform", c.key, c.tr, err)
		}
	}
	res, err := e.svc.Process(ctx, "photos", "wide.png", variants.Transform{Mode: variants.ResizeToLimit, Width: 100})
	if err != nil {
		t.Fatalf("bounded limit: %v", err)
	}
	img, _ := e.decode(t, res.Key)
	if b := img.Bounds(); b.Dx() != 100 || b.Dy() != 1 {
		t.Fatalf("limit = %v", b)
	}
}

func TestOutputPixelsAreBounded(t *testing.T) {
	e := newEnv(t, func(c *variants.Config) { c.MaxInputPixels = 1000; c.MaxOutputDimension = 4096 })
	ctx := context.Background()
	e.put(t, "small.png", pngOf(t, 10, 10))
	for _, tr := range []variants.Transform{
		{Mode: variants.ResizeToFill, Width: 100, Height: 100},
		{Mode: variants.ResizeToFit, Width: 100, Height: 100},
	} {
		if _, err := e.svc.Process(ctx, "photos", "small.png", tr); !errors.Is(err, variants.ErrInvalidTransform) {
			t.Errorf("%v = %v, want ErrInvalidTransform", tr, err)
		}
	}
	if _, err := e.svc.Process(ctx, "photos", "small.png", variants.Transform{Mode: variants.ResizeToFill, Width: 25, Height: 40}); err != nil {
		t.Errorf("1000-pixel output rejected: %v", err)
	}
	eBig := newEnv(t, func(c *variants.Config) { c.MaxInputPixels = 1000; c.MaxOutputDimension = 1 << 40 })
	eBig.put(t, "small.png", pngOf(t, 10, 10))
	if _, err := eBig.svc.Process(ctx, "photos", "small.png", variants.Transform{Mode: variants.ResizeToFill, Width: 1 << 32, Height: 1 << 32}); !errors.Is(err, variants.ErrInvalidTransform) {
		t.Errorf("overflow dimensions = %v, want ErrInvalidTransform", err)
	}
}
