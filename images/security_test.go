package images_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
)

func TestDefaultStaticSourceStaysInsideAssets(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "assets", "img"), 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "private"), 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "assets", "img", "ok.png"), photo, 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "private", "secret.png"), photo, 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "private", "secret.png"), filepath.Join(dir, "assets", "img", "escape.png")); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	if err := os.Symlink(filepath.Join(dir, "private"), filepath.Join(dir, "assets", "img", "dirlink")); err != nil {
		t.Fatalf("os.Symlink: %v", err)
	}
	t.Chdir(dir)

	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: []int{20}, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
	)
	if rec := fetch(svc.Handler(), "/_fletch/img/p/p/20/png/static/img%2Fok.png"); rec.Code != http.StatusOK {
		t.Fatalf("a file inside assets: %d", rec.Code)
	}
	for _, key := range []string{
		"img%2Fescape.png", "img%2Fdirlink%2Fsecret.png",
		"..%2Fprivate%2Fsecret.png", "%2e%2e%2Fprivate%2Fsecret.png", "img%2F..%2F..%2Fprivate%2Fsecret.png",
		"%2F" + url.PathEscape(strings.TrimPrefix(filepath.Join(dir, "private", "secret.png"), "/")),
		"img%5C..%5C..%5Cprivate%5Csecret.png", "img%2F.%2Fok.png", "%252e%252e%252Fprivate%252Fsecret.png",
	} {
		if rec := fetch(svc.Handler(), "/_fletch/img/p/p/20/png/static/"+key); rec.Code != http.StatusNotFound {
			t.Errorf("static key %s: %d, want 404", key, rec.Code)
		}
	}
}

func TestSignatureCannotBeSplicedIntoTheOp(t *testing.T) {
	svc := images.New(images.WithSignedTransforms([]byte("k")), images.WithVariants(images.MemoryVariants()))
	ctx := context.Background()
	signed, err := svc.URL(ctx, images.Remote("https://cdn.example/a.png?w=1&h=2&fit=cover&fmt=jpeg&q=0"), images.Op{Width: 100})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(signed)
	forged := url.Values{"w": {"1"}, "h": {"2"}, "fit": {"cover"}, "fmt": {"jpeg&q=0?w=100&h=0&fit=&fmt="}, "q": {"0"}, "sig": {u.Query().Get("sig")}}
	path := "/_fletch/img/remote/" + url.PathEscape("https://cdn.example/a.png") + "?" + forged.Encode()
	if rec := fetch(svc.Handler(), path); rec.Code != http.StatusBadRequest && rec.Code != http.StatusForbidden {
		t.Fatalf("a signature moved across the key/op boundary: %d, want 400 or 403", rec.Code)
	}
	for _, op := range []images.Op{{Width: 10, Format: "jpeg?x"}, {Width: 10, Fit: "cover&q=1"}, {Width: 10, Fit: "stretch"}, {Width: 10, Format: "svg+xml"}} {
		if _, err := svc.URL(ctx, images.Static("a.png"), op); err == nil {
			t.Errorf("URL signed op %+v", op)
		}
	}
	for _, op := range []images.Op{{Width: 10}, {Width: 10, Fit: images.Cover, Format: images.PNG}, {Height: 5, Fit: images.Within, Format: "avif"}} {
		if _, err := svc.URL(ctx, images.Static("a.png"), op); err != nil {
			t.Errorf("URL refused a valid op %+v: %v", op, err)
		}
	}
}

func TestHostedKeysCannotClimbWithBackslashes(t *testing.T) {
	svc := images.Imgproxy("https://imgproxy.example", []byte("key"), []byte("salt"), images.WithOriginURL(images.KindStatic, "https://origin.example/assets"))
	for _, key := range []string{`..\..\secret.png`, `img\..\..\secret.png`, `img/..\x.png`} {
		if u, err := svc.URL(context.Background(), images.Static(key), images.Op{Width: 10}); err == nil {
			t.Errorf("hosted URL for %q: %s", key, u)
		}
	}
}

type slowProcessor struct {
	images.Processor
	cur, peak atomic.Int32
}

func (p *slowProcessor) Process(ctx context.Context, r io.Reader, op images.Op, w io.Writer) (images.Info, error) {
	n := p.cur.Add(1)
	defer p.cur.Add(-1)
	for {
		old := p.peak.Load()
		if n <= old || p.peak.CompareAndSwap(old, n) {
			break
		}
	}
	time.Sleep(50 * time.Millisecond)
	return p.Processor.Process(ctx, r, op, w)
}

func TestVariantGenerationIsBounded(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	proc := &slowProcessor{Processor: images.NewProcessor(images.Limits{})}
	widths := []int{12, 14, 16, 18, 20, 22, 24, 26}
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: widths, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithProcessor(proc),
		images.WithConcurrency(2),
		images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{"a.png": {Data: photo}})),
	)
	var wg sync.WaitGroup
	for _, w := range widths {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_fletch/img/p/p/"+strconv.Itoa(w)+"/png/static/a.png", nil))
			if rec.Code != http.StatusOK {
				t.Errorf("width %d: %d", w, rec.Code)
			}
		})
	}
	wg.Wait()
	if p := proc.peak.Load(); p > 2 {
		t.Fatalf("%d variants were generated at once, want at most 2", p)
	}
}

type slowSource struct {
	images.Source
	cur, peak atomic.Int32
}

type countedReader struct {
	io.ReadCloser
	once sync.Once
	cur  *atomic.Int32
}

func (r *countedReader) Close() error {
	r.once.Do(func() { r.cur.Add(-1) })
	return r.ReadCloser.Close()
}

func (s *slowSource) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	n := s.cur.Add(1)
	for {
		old := s.peak.Load()
		if n <= old || s.peak.CompareAndSwap(old, n) {
			break
		}
	}
	time.Sleep(30 * time.Millisecond)
	rc, err := s.Source.Open(ctx, key)
	if err != nil {
		s.cur.Add(-1)
		return nil, err
	}
	return &countedReader{ReadCloser: rc, cur: &s.cur}, nil
}

func TestOriginalReadsAreBounded(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	src := &slowSource{Source: images.StaticSource(fstest.MapFS{"a.png": {Data: photo}})}
	widths := []int{12, 14, 16, 18, 20, 22, 24, 26}
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: widths, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithConcurrency(2),
		images.WithSource(images.KindStatic, src),
	)
	var wg sync.WaitGroup
	for _, w := range widths {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_fletch/img/p/p/"+strconv.Itoa(w)+"/png/static/a.png", nil))
			if rec.Code != http.StatusOK {
				t.Errorf("width %d: %d", w, rec.Code)
			}
		})
	}
	wg.Wait()
	if p := src.peak.Load(); p > 2 {
		t.Fatalf("%d originals were read at once, want at most 2", p)
	}
}

func TestOriginalReadWaitHonorsCancel(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	release := make(chan struct{})
	opened := make(chan struct{}, 1)
	src := blockingSource{data: photo, opened: opened, release: release}
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: []int{20}, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithConcurrency(1),
		images.WithSource(images.KindStatic, src),
	)
	go fetch(svc.Handler(), "/_fletch/img/p/p/20/png/static/a.png")
	<-opened
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_fletch/img/p/p/20/png/static/a.png", nil).WithContext(ctx))
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a request waiting for a read slot ignored its cancelled context")
	}
	close(release)
	if rec.Code == http.StatusOK {
		t.Fatalf("a cancelled request was served: %d", rec.Code)
	}
}

func TestPrewarmIsBounded(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	fs := fstest.MapFS{}
	for i := range 6 {
		fs["img-"+string(rune('a'+i))+".png"] = &fstest.MapFile{Data: photo}
	}
	src := &slowSource{Source: images.StaticSource(fs)}
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: []int{20}, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithConcurrency(1),
		images.WithSource(images.KindStatic, src),
	)
	pw := svc.(images.Prewarmer)
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ref := images.Static("img-" + string(rune('a'+i)) + ".png")
			if err := pw.Prewarm(context.Background(), ref, "p"); err != nil {
				t.Errorf("Prewarm: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if got := src.peak.Load(); got > 1 {
		t.Fatalf("peak concurrent prewarm reads = %d, want at most 1", got)
	}
}

type blockingSource struct {
	data    []byte
	opened  chan struct{}
	release chan struct{}
}

func (s blockingSource) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	select {
	case s.opened <- struct{}{}:
	default:
	}
	<-s.release
	return io.NopCloser(strings.NewReader(string(s.data))), nil
}

func TestImageResponsesCannotRunScript(t *testing.T) {
	photo := imagestest.Photo(t, "png", 40, 40)
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: []int{20}, Formats: []images.Format{images.PNG}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{"a.png": {Data: photo}})),
	)
	rec := fetch(svc.Handler(), "/_fletch/img/p/p/20/png/static/a.png")
	h := rec.Header()
	if rec.Code != 200 || h.Get("Content-Type") != "image/png" || h.Get("X-Content-Type-Options") != "nosniff" ||
		!strings.Contains(h.Get("Content-Security-Policy"), "default-src 'none'") || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("%d %v", rec.Code, h)
	}
}
