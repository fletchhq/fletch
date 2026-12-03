package images_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
)

// gatedProcessor blocks Process until release is closed or its ctx ends,
// and panics on the calls listed in panicOn (1-based).
type gatedProcessor struct {
	images.Processor
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
	panicOn int32
}

func (p *gatedProcessor) Process(ctx context.Context, r io.Reader, op images.Op, w io.Writer) (images.Info, error) {
	n := p.calls.Add(1)
	if n == p.panicOn {
		panic("processor exploded")
	}
	select {
	case p.entered <- struct{}{}:
	default:
	}
	select {
	case <-p.release:
	case <-ctx.Done():
		return images.Info{}, ctx.Err()
	}
	return p.Processor.Process(ctx, r, op, w)
}

func gatedService(t *testing.T, p *gatedProcessor) http.Handler {
	t.Helper()
	p.Processor = images.NewProcessor(images.Limits{})
	return images.New(
		images.WithProcessor(p),
		images.WithPresets(images.Preset{Name: "p", Widths: []int{20}, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{"a.png": {Data: imagestest.Photo(t, "png", 40, 40)}})),
	).Handler()
}

const gatedTarget = "/_fletch/img/p/p/20/png/static/a.png"

func serveAsync(h http.Handler, req *http.Request) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		done <- rec
	}()
	return done
}

// TestVariantSurvivesFirstCallerCancel: a visitor who leaves mid-generation
// gets their own request back at once, and the generation goes on for the
// request that joins it, instead of failing it with the first visitor's
// context.Canceled.
func TestVariantSurvivesFirstCallerCancel(t *testing.T) {
	p := &gatedProcessor{entered: make(chan struct{}, 1), release: make(chan struct{})}
	h := gatedService(t, p)

	ctx, cancel := context.WithCancel(context.Background())
	first := serveAsync(h, httptest.NewRequest(http.MethodGet, gatedTarget, nil).WithContext(ctx))
	select {
	case <-p.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("generation never started")
	}
	cancel()
	select {
	case <-first:
	case <-time.After(time.Second):
		t.Fatal("the canceled caller did not return promptly")
	}

	second := serveAsync(h, httptest.NewRequest(http.MethodGet, gatedTarget, nil))
	time.Sleep(50 * time.Millisecond)
	close(p.release)
	select {
	case rec := <-second:
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("second caller = %d %q", rec.Code, rec.Body.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("second caller hung")
	}
	if n := p.calls.Load(); n != 1 {
		t.Fatalf("Process ran %d times; the canceled caller aborted the shared generation", n)
	}
}

// TestVariantPanicDoesNotWedgeTheKey: a processor panic fails the requests
// waiting on that generation and leaves the key usable for the next one.
func TestVariantPanicDoesNotWedgeTheKey(t *testing.T) {
	p := &gatedProcessor{entered: make(chan struct{}, 1), release: make(chan struct{}), panicOn: 1}
	close(p.release)
	h := gatedService(t, p)

	select {
	case rec := <-serveAsync(h, httptest.NewRequest(http.MethodGet, gatedTarget, nil)):
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("panicking generation = %d", rec.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("panicking generation hung")
	}
	select {
	case rec := <-serveAsync(h, httptest.NewRequest(http.MethodGet, gatedTarget, nil)):
		if rec.Code != http.StatusOK {
			t.Fatalf("request after the panic = %d", rec.Code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request after the panic hung: the flight was never cleared")
	}
}
