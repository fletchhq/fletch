package rt_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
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

type memStore map[string][]byte

func (m memStore) Open(_ context.Context, key string) (io.ReadCloser, error) {
	b, ok := m[key]
	if !ok {
		return nil, errors.New("storage: not found")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func storedService(t *testing.T, store memStore, auth images.Authorizer) images.Service {
	t.Helper()
	return images.New(
		images.WithVariants(images.MemoryVariants()),
		images.WithSource(images.KindStatic, images.StaticSource(fstest.MapFS{})),
		images.WithSource(images.KindStored, images.StorageSource(store)),
		images.WithAuthorizer(auth),
		images.WithSignedTransforms([]byte("k")),
		images.WithPresets(images.Preset{Name: "card", Widths: []int{200, 400}}),
	)
}

func allow(context.Context, images.Ref) error { return nil }

func TestMissingStoredImageDegradesToPlainImg(t *testing.T) {
	svc := storedService(t, memStore{}, images.AuthorizerFunc(allow))
	c := rt.Picture(images.Stored("listings/1/a.jpg"), rt.Options{Preset: "card", Class: "c"}, `a "b"`)
	var out bytes.Buffer
	if err := c.Render(rt.WithService(context.Background(), svc), &out); err != nil {
		t.Fatalf("missing image failed the render: %v", err)
	}
	got := out.String()
	for _, want := range []string{"<img", `alt="a &#34;b&#34;"`, `class="c"`, "200w", "400w", `data-missing="true"`} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	for _, bad := range []string{"width=", "height=", "<picture"} {
		if strings.Contains(got, bad) {
			t.Errorf("unexpected %q in %s", bad, got)
		}
	}
}

func TestAuthorizerErrorsAreNeverMasked(t *testing.T) {
	denied := errors.New("denied")
	for name, auth := range map[string]images.Authorizer{
		"denied":          images.AuthorizerFunc(func(context.Context, images.Ref) error { return denied }),
		"wraps not found": images.AuthorizerFunc(func(context.Context, images.Ref) error { return fmt.Errorf("owner lookup: %w", images.ErrNotFound) }),
	} {
		t.Run(name, func(t *testing.T) {
			svc := storedService(t, memStore{"k": nil}, auth)
			c := rt.Picture(images.Stored("k"), rt.Options{Preset: "card"}, "")
			var out bytes.Buffer
			err := c.Render(rt.WithService(context.Background(), svc), &out)
			if err == nil {
				t.Fatalf("authorizer error was masked; rendered %q", out.String())
			}
			if out.Len() != 0 {
				t.Errorf("wrote %q despite the denial", out.String())
			}
		})
	}
	t.Run("no authorizer", func(t *testing.T) {
		svc := storedService(t, memStore{}, nil)
		err := rt.Picture(images.Stored("k"), rt.Options{Preset: "card"}, "").Render(rt.WithService(context.Background(), svc), io.Discard)
		if !errors.Is(err, images.ErrNoAuthorizer) {
			t.Fatalf("err = %v, want ErrNoAuthorizer", err)
		}
	})
}
