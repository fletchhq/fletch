package prewarm_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
	"github.com/fletchhq/fletch/images/prewarm"
	"github.com/fletchhq/fletch/quiver"
)

type countingProc struct {
	images.Processor
	encodes atomic.Int32
}

func (c *countingProc) Process(ctx context.Context, r io.Reader, op images.Op, w io.Writer) (images.Info, error) {
	c.encodes.Add(1)
	return c.Processor.Process(ctx, r, op, w)
}

type uploads struct {
	mu    sync.Mutex
	files map[string][]byte
}

func (u *uploads) Open(_ context.Context, key string) (io.ReadCloser, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	b, ok := u.files[key]
	if !ok {
		return nil, images.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }

func (c *clock) advance(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func setup(t *testing.T) (images.Service, quiver.Queue, *countingProc, *uploads, *clock) {
	t.Helper()
	clk := &clock{t: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	proc := &countingProc{Processor: images.NewProcessor(images.Limits{})}
	store := &uploads{files: map[string][]byte{}}
	svc := images.New(
		images.WithPresets(
			images.Preset{Name: "avatar", Widths: []int{48, 96}, Aspect: images.Ratio(1, 1), Formats: []images.Format{images.PNG}, Placeholder: images.Blur},
			images.Preset{Name: "hero", Widths: []int{200}},
		),
		images.WithProcessor(proc),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStored, images.StorageSource(store)),
		images.WithAuthorizer(images.AuthorizerFunc(func(context.Context, images.Ref) error { return nil })),
	)
	q := quiver.Memory(quiver.WithClock(clk.now))
	if err := prewarm.Register(q, svc); err != nil {
		t.Fatal(err)
	}
	return svc, q, proc, store, clk
}

func get(t *testing.T, h http.Handler, u string) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, u, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", u, rec.Code)
	}
}

func TestUploadEnqueuesPrewarm(t *testing.T) {
	ctx := context.Background()
	svc, q, proc, store, _ := setup(t)

	store.files["u/7.png"] = imagestest.Photo(t, "png", 300, 200)
	if err := prewarm.Enqueue(ctx, q, images.Stored("u/7.png"), "avatar"); err != nil {
		t.Fatal(err)
	}
	if proc.encodes.Load() != 0 {
		t.Fatal("Enqueue encoded on the caller's goroutine")
	}
	n, err := q.RunDue(ctx)
	if err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v; want 1 job", n, err)
	}
	if got := proc.encodes.Load(); got != 2 {
		t.Fatalf("prewarm job ran %d encodes, want 2", got)
	}

	pic, err := svc.Picture(ctx, images.Stored("u/7.png"), "avatar")
	if err != nil {
		t.Fatal(err)
	}
	for e := range strings.SplitSeq(pic.Srcset, ", ") {
		u, _, _ := strings.Cut(e, " ")
		get(t, svc.Handler(), u)
	}
	if got := proc.encodes.Load(); got != 2 {
		t.Errorf("serving the prewarmed avatar encoded %d more times", got-2)
	}

	if err := prewarm.Enqueue(ctx, q, images.Stored("u/7.png")); err != nil {
		t.Fatal(err)
	}
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("RunDue = %d, %v", n, err)
	}
	if got := proc.encodes.Load(); got != 3 {
		t.Errorf("prewarming all presets ran %d new encodes, want 1 (hero)", got-2)
	}
}

func TestPrewarmRetriesUntilTheUploadLands(t *testing.T) {
	ctx := context.Background()
	_, q, proc, store, clk := setup(t)

	if err := prewarm.Enqueue(ctx, q, images.Stored("u/late.png"), "hero"); err != nil {
		t.Fatal(err)
	}
	if n, _ := q.RunDue(ctx); n != 1 {
		t.Fatalf("first attempt: ran %d jobs", n)
	}
	if proc.encodes.Load() != 0 {
		t.Fatal("a missing original was encoded")
	}
	store.mu.Lock()
	store.files["u/late.png"] = imagestest.Photo(t, "png", 400, 300)
	store.mu.Unlock()
	clk.advance(time.Hour)
	if n, err := q.RunDue(ctx); err != nil || n != 1 {
		t.Fatalf("retry: RunDue = %d, %v", n, err)
	}
	if got := proc.encodes.Load(); got != 1 {
		t.Errorf("retry ran %d encodes, want 1", got)
	}
}

func TestJobRefRoundTrip(t *testing.T) {
	for _, ref := range []images.Ref{images.Static("img/a.png"), images.Stored("u/1"), images.Remote("https://cdn.example.com/x.jpg")} {
		got, err := prewarm.Job{RefKind: string(ref.Kind()), RefKey: ref.Key()}.Ref()
		if err != nil || got != ref {
			t.Errorf("%s: Ref() = %s, %v", ref, got, err)
		}
	}
	for _, bad := range []prewarm.Job{{RefKind: "ftp", RefKey: "x"}, {RefKind: "stored"}} {
		if _, err := bad.Ref(); err == nil {
			t.Errorf("%+v: no error", bad)
		}
	}
}

func TestRegisterAndEnqueueErrors(t *testing.T) {
	q := quiver.Memory()
	if err := prewarm.Register(q, images.Imgproxy("https://imgproxy.example.com", nil, nil)); !errors.Is(err, prewarm.ErrNotPrewarmer) {
		t.Errorf("Register with a hosted service: err = %v", err)
	}
	if err := prewarm.Enqueue(context.Background(), q, images.Ref{}); err == nil {
		t.Error("Enqueue of an empty ref succeeded")
	}
}
