package images_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/images"
	"github.com/fletchhq/fletch/images/imagestest"
)

const testMaxBytes = 1 << 20

func newService(t *testing.T, f imagestest.Fixture) images.Service {
	t.Helper()

	opts := []images.Option{
		images.WithPresets(f.Presets...),
		images.WithProcessor(f.Processor),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStatic, images.StaticSource(f.Static)),
	}
	if f.Stored != nil {
		opts = append(opts, images.WithSource(images.KindStored, images.StorageSource(f.Stored)))
	}
	if f.Authorizer != nil {
		opts = append(opts, images.WithAuthorizer(f.Authorizer))
	}
	if f.SigningKey != nil {
		opts = append(opts, images.WithSignedTransforms(f.SigningKey))
	}
	return images.New(opts...)
}

func TestConformanceMemory(t *testing.T) {
	imagestest.Run(t, imagestest.Suite{
		Processor:  images.NewProcessor(images.Limits{MaxBytes: testMaxBytes}),
		MaxBytes:   testMaxBytes,
		NewStore:   func(*testing.T) images.VariantStore { return images.MemoryVariants() },
		NewService: newService,
	})
}

func TestConformanceDisk(t *testing.T) {
	imagestest.Run(t, imagestest.Suite{
		NewStore: func(t *testing.T) images.VariantStore {
			t.Helper()

			return images.DiskVariants(filepath.Join(t.TempDir(), "variants"))
		},
		NewService: func(t *testing.T, f imagestest.Fixture) images.Service {
			t.Helper()

			return images.New(
				images.WithPresets(f.Presets...),
				images.WithProcessor(f.Processor),
				images.WithVariants(images.DiskVariants(filepath.Join(t.TempDir(), "variants"))),
				images.WithSource(images.KindStatic, images.StaticSource(f.Static)),
				images.WithSource(images.KindStored, images.StorageSource(f.Stored)),
				images.WithAuthorizer(f.Authorizer),
				images.WithSignedTransforms(f.SigningKey),
			)
		},
		Processor: images.NewProcessor(images.Limits{}),
	})
}

func TestDiskVariantsLazyAndConfined(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "variants")
	store := images.DiskVariants(dir)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("DiskVariants created %s before first use", dir)
	}
	ctx := context.Background()
	key := images.NewVariantKey("h", images.Op{Width: 1}, "p")
	if _, _, err := store.Get(ctx, key); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("Get = %v", err)
	}

	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(dir, key.String()[:2])); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := store.Put(ctx, key, strings.NewReader("x"), images.Info{}); err == nil {
		t.Fatal("Put followed a symlink out of the store")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("Put wrote outside the store: %v", entries)
	}
}

func TestStaticSourceRejectsTraversal(t *testing.T) {
	src := images.StaticSource(fstest.MapFS{"img/a.png": {Data: []byte("a")}})
	for _, key := range []string{"../secret", "/etc/passwd", "img/../../x", "", "."} {
		if _, err := src.Open(context.Background(), key); !errors.Is(err, images.ErrNotFound) {
			t.Errorf("%q: err = %v", key, err)
		}
	}
}

func TestRemoteSourceRefusals(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("image"))
	}))
	defer srv.Close()
	src := images.RemoteSource(srv.URL, "https://images.example.com")
	ctx := context.Background()
	for name, target := range map[string]string{
		"loopback":    srv.URL + "/a.png",
		"plain http":  "http://images.example.com/a.png",
		"not listed":  "https://evil.example.com/a.png",
		"credentials": "https://user:pw@images.example.com/a.png",
	} {
		_, err := src.Open(ctx, target)
		if !errors.Is(err, images.ErrForbiddenOrigin) {
			t.Errorf("%s: err = %v, want ErrForbiddenOrigin", name, err)
		}
	}
}

func TestRemoteOffByDefault(t *testing.T) {
	svc := images.New(images.WithPresets(images.Preset{Name: "p", Widths: []int{10}}), images.WithVariants(images.MemoryVariants()))
	if _, err := svc.Picture(context.Background(), images.Remote("https://images.example.com/a.png"), "p"); !errors.Is(err, images.ErrNotFound) {
		t.Fatalf("remote ref without WithRemote: err = %v", err)
	}
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_fletch/img/p/p/10/jpeg/remote/https:%2F%2Fimages.example.com%2Fa.png", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("remote preset URL without WithRemote = %d", rec.Code)
	}
	if got := images.New(images.WithRemote("https://images.example.com")).Describe().Sources; len(got) != 3 || got[2] != "remote" {
		t.Fatalf("Sources with WithRemote = %v", got)
	}
}

func TestStoredNeedsAuthorizer(t *testing.T) {
	photo := imagestest.Photo(t, "png", 20, 20)
	svc := images.New(
		images.WithPresets(images.Preset{Name: "p", Widths: []int{10}}),
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStored, images.StorageSource(opener{"k": photo})),
	)
	if _, err := svc.Picture(context.Background(), images.Stored("k"), "p"); !errors.Is(err, images.ErrNoAuthorizer) {
		t.Fatalf("err = %v, want ErrNoAuthorizer", err)
	}
}

func TestPresetVariants(t *testing.T) {
	src := images.Info{Format: images.JPEG, Width: 1000, Height: 500}
	encodes := []images.Format{images.JPEG, images.PNG}
	hero := images.Preset{Name: "hero", Widths: []int{640, 960, 1280, 1920}, Formats: []images.Format{images.WebP, images.JPEG}}
	vs := images.PresetVariants(hero, src, encodes)
	var got []string
	for _, v := range vs {
		got = append(got, string(v.Op.Format)+":"+strconv.Itoa(v.Width)+"x"+strconv.Itoa(v.Height))
	}
	if want := "jpeg:640x320 jpeg:960x480 jpeg:1000x500"; strings.Join(got, " ") != want {
		t.Fatalf("variants = %v, want %s (no WebP encoder, no upscaling, duplicates dropped)", got, want)
	}
	avatar := images.Preset{Name: "avatar", Widths: []int{48}, Aspect: images.Ratio(1, 1)}
	vs = images.PresetVariants(avatar, images.Info{Format: images.GIF, Width: 300, Height: 200}, encodes)
	if len(vs) != 1 || vs[0].Op.Fit != images.Cover || vs[0].Op.Format != images.PNG || vs[0].Width != 48 || vs[0].Height != 48 {
		t.Fatalf("avatar variants = %+v", vs)
	}
}

type opener map[string][]byte

func (o opener) Open(_ context.Context, key string) (io.ReadCloser, error) {
	b, ok := o[key]
	if !ok {
		return nil, images.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}
