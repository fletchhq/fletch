package images_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
)

type countingProc struct {
	images.Processor
	process, placeholder atomic.Int32
}

func (c *countingProc) Process(ctx context.Context, r io.Reader, op images.Op, w io.Writer) (images.Info, error) {
	c.process.Add(1)
	return c.Processor.Process(ctx, r, op, w)
}

func (c *countingProc) Placeholder(ctx context.Context, r io.Reader, spec images.PlaceholderSpec) (string, error) {
	c.placeholder.Add(1)
	return c.Processor.Placeholder(ctx, r, spec)
}

func TestPrewarmFillsEveryVariant(t *testing.T) {
	ctx := context.Background()
	proc := &countingProc{Processor: images.NewProcessor(images.Limits{})}
	var authCalls atomic.Int32
	svc := images.New(
		images.WithPresets(
			images.Preset{Name: "card", Widths: []int{50, 100}, Aspect: images.Ratio(4, 3), Formats: []images.Format{images.PNG, images.JPEG}, Placeholder: images.Blur},
			images.Preset{Name: "thumb", Widths: []int{24}},
			images.Preset{Name: "hero", Widths: []int{80}},
		),
		images.WithProcessor(proc),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStored, images.StorageSource(opener{"u/1.png": imagestest.Photo(t, "png", 160, 120)})),
		images.WithAuthorizer(images.AuthorizerFunc(func(context.Context, images.Ref) error { authCalls.Add(1); return nil })),
	)
	pw, ok := svc.(images.Prewarmer)
	if !ok {
		t.Fatal("the local service is not a Prewarmer")
	}
	ref := images.Stored("u/1.png")

	if err := pw.Prewarm(ctx, ref, "card", "thumb"); err != nil {
		t.Fatal(err)
	}
	if got := proc.process.Load(); got != 5 {
		t.Errorf("Prewarm ran %d encodes, want 5 (card: 2 widths x 2 formats, thumb: 1)", got)
	}
	if got := proc.placeholder.Load(); got != 1 {
		t.Errorf("Prewarm made %d placeholders, want 1", got)
	}
	if authCalls.Load() != 0 {
		t.Error("Prewarm called the Authorizer")
	}

	before := proc.process.Load()
	if err := pw.Prewarm(ctx, ref, "card", "thumb"); err != nil {
		t.Fatal(err)
	}
	if proc.process.Load() != before || proc.placeholder.Load() != 1 {
		t.Error("a second Prewarm encoded again")
	}

	for _, preset := range []string{"card", "thumb"} {
		pic, err := svc.Picture(ctx, ref, preset)
		if err != nil {
			t.Fatal(err)
		}
		sets := []string{pic.Srcset}
		for _, s := range pic.Sources {
			sets = append(sets, s.Srcset)
		}
		for _, set := range sets {
			for e := range strings.SplitSeq(set, ", ") {
				u, _, _ := strings.Cut(e, " ")
				rec := httptest.NewRecorder()
				svc.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s = %d", u, rec.Code)
				}
			}
		}
	}
	if proc.process.Load() != before || proc.placeholder.Load() != 1 {
		t.Errorf("serving prewarmed presets encoded %d more times and made %d more placeholders", proc.process.Load()-before, proc.placeholder.Load()-1)
	}

	if err := pw.Prewarm(ctx, ref); err != nil {
		t.Fatal(err)
	}
	if got := proc.process.Load() - before; got != 1 {
		t.Errorf("Prewarm with no names made %d new variants, want 1 (hero)", got)
	}
}

func TestPrewarmErrors(t *testing.T) {
	ctx := context.Background()
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: []int{10}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStored, images.StorageSource(opener{"bad": []byte("not an image")})),
	).(images.Prewarmer)
	if err := svc.Prewarm(ctx, images.Stored("bad"), "nope"); !errors.Is(err, images.ErrUnknownPreset) {
		t.Errorf("unknown preset: err = %v", err)
	}
	if err := svc.Prewarm(ctx, images.Stored("missing"), "p"); !errors.Is(err, images.ErrNotFound) {
		t.Errorf("missing original: err = %v", err)
	}
	if err := svc.Prewarm(ctx, images.Stored("bad"), "p"); !errors.Is(err, images.ErrUnsupported) {
		t.Errorf("undecodable original: err = %v", err)
	}
	if err := svc.Prewarm(ctx, images.Ref{}); err == nil {
		t.Error("empty ref was accepted")
	}
	if _, ok := images.Imgproxy("https://x", nil, nil).(images.Prewarmer); ok {
		t.Error("a hosted service claims to prewarm")
	}
}
