package fletch

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/live/client"
	"github.com/fletchhq/fletch/router"
)

type fakeMailer struct{}

func (fakeMailer) Send(context.Context, Message) error { return nil }
func (fakeMailer) Describe() ax.SubsystemInfo {
	return ax.SubsystemInfo{Provider: "mail.fake", Settings: map[string]string{"token": "[redacted]"}}
}

func TestInspectReportsConfiguredProviders(t *testing.T) {
	app := New(
		WithMailer(fakeMailer{}),
		WithImages(images.New(images.WithPresets(images.Preset{
			Name: "avatar", Widths: []int{48, 96}, Aspect: images.Ratio(1, 1), Fit: images.Cover,
			Formats: []images.Format{images.WebP, images.JPEG},
		}))),
		WithAssets(assets.NewFSResolver(fstest.MapFS{}, assets.Manifest{Entries: map[string]assets.Asset{
			"app.css": {Logical: "app.css", URL: "/assets/app.1234.css"},
		}}, assets.WithCDN("https://cdn.example.com"))),
	)
	rep := app.Inspect()
	if rep.Fletch != Version || len(rep.Subsystems) != 9 {
		t.Fatalf("report = %+v", rep)
	}
	if m := rep.Subsystems["mailer"]; m.Provider != "mail.fake" || m.Settings["token"] != "[redacted]" {
		t.Errorf("mailer = %+v", m)
	}
	if rep.Assets.CDN != "https://cdn.example.com" || rep.Assets.Manifest.Entries != 1 {
		t.Errorf("assets = %+v", rep.Assets)
	}
	if len(rep.Images.Presets) != 1 {
		t.Fatalf("images = %+v", rep.Images)
	}
	p := rep.Images.Presets[0]
	if p.Name != "avatar" || p.Aspect != "1:1" || p.Fit != "cover" || strings.Join(p.Formats, ",") != "webp,jpeg" {
		t.Errorf("preset = %+v", p)
	}
	if rep.Elements == nil {
		t.Error("elements must be an empty list, not null")
	}
}

func TestHandlerServesRoutesAssetsAndRuntime(t *testing.T) {
	fsys := fstest.MapFS{"app.1234.css": {Data: []byte("body{}")}}
	app := New(
		WithAssets(assets.NewFSResolver(fsys, assets.Manifest{Entries: map[string]assets.Asset{
			"app.css": {Logical: "app.css", URL: "/assets/app.1234.css", ContentType: "text/css"},
		}})),
		WithRoutes(func(r *router.Router) {
			r.Handle(http.MethodGet, "/hello/{name}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, "hi "+r.PathValue("name"))
			}))
		}),
	)
	for path, want := range map[string]string{
		"/hello/ada":           "hi ada",
		"/assets/app.1234.css": "body{}",
		client.Path():          "",
	} {
		rec := httptest.NewRecorder()
		app.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), want) {
			t.Errorf("GET %s = %d %q", path, rec.Code, rec.Body.String())
		}
	}
}

func TestDiskStoreStaysInsideRoot(t *testing.T) {
	ctx := context.Background()
	s := newDiskStore(t.TempDir())
	if err := s.Put(ctx, "a/b.txt", strings.NewReader("hello")); err != nil {
		t.Fatal(err)
	}
	f, err := s.Open(ctx, "a/b.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "hello" {
		t.Fatalf("read %q", b)
	}
	if err := s.Put(ctx, "../escape.txt", strings.NewReader("x")); err == nil {
		t.Fatal("a key outside the root was written")
	}
	if err := s.Delete(ctx, "a/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open(ctx, "a/b.txt"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: %v", err)
	}
}

func TestMemoryCacheEvictsLeastRecentlyUsedAndExpires(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(0, 0)
	c := newMemoryCache(10)
	c.now = func() time.Time { return now }
	c.Set(ctx, "a", []byte("aaaa"), 0)
	c.Set(ctx, "b", []byte("bbbb"), time.Second)
	c.Get(ctx, "a")
	c.Set(ctx, "c", []byte("cccc"), 0)
	if _, ok, _ := c.Get(ctx, "b"); ok {
		t.Error("b should have been evicted as least recently used")
	}
	if v, ok, _ := c.Get(ctx, "a"); !ok || string(v) != "aaaa" {
		t.Errorf("a = %q %v", v, ok)
	}
	c.Set(ctx, "d", []byte("dd"), time.Second)
	now = now.Add(time.Second)
	if _, ok, _ := c.Get(ctx, "d"); ok {
		t.Error("d should have expired")
	}
	if c.size != 8 {
		t.Errorf("size = %d, want 8", c.size)
	}
}

func TestInProcessDefaults(t *testing.T) {
	ctx := context.Background()

	q := newMemoryQueue(1)
	q.Enqueue(ctx, Job{Kind: "email", Payload: []byte("1")})
	if j, err := q.Dequeue(ctx); err != nil || j.Kind != "email" {
		t.Errorf("dequeue = %+v %v", j, err)
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	if _, err := q.Dequeue(short); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("empty dequeue = %v", err)
	}

	s := newMemorySessions()
	s.Save(ctx, "sid", []byte("data"), 0)
	if b, err := s.Load(ctx, "sid"); err != nil || string(b) != "data" {
		t.Errorf("load = %q %v", b, err)
	}
	s.Delete(ctx, "sid")
	if _, err := s.Load(ctx, "sid"); !errors.Is(err, ErrNotFound) {
		t.Errorf("load after delete = %v", err)
	}

	b := newMemoryBroker()
	var got bytes.Buffer
	stop, _ := b.Subscribe(ctx, "t", func(m []byte) { got.Write(m) })
	b.Publish(ctx, "t", []byte("one"))
	stop()
	b.Publish(ctx, "t", []byte("two"))
	if got.String() != "one" || len(b.subs) != 0 {
		t.Errorf("broker delivered %q, subs %v", got.String(), b.subs)
	}

	if _, err := (noAuth{}).Authenticate(httptest.NewRequest(http.MethodGet, "/", nil)); !errors.Is(err, ErrUnauthenticated) {
		t.Errorf("auth = %v", err)
	}
}
