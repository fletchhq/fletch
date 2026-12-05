package plugin

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/crest/ast"
)

func TestDirSinkConcurrentIdempotent(t *testing.T) {
	dir := t.TempDir()
	s := DirSink(dir, "/assets/")
	data := []byte("artifact bytes")
	refs := make([]AssetRef, 16)
	var wg sync.WaitGroup
	for i := range refs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := s.Emit(context.Background(), "codeshot", ".png", data)
			if err != nil {
				t.Error(err)
			}
			refs[i] = r
		}()
	}
	wg.Wait()
	for _, r := range refs[1:] {
		if r != refs[0] {
			t.Fatalf("refs differ: %+v vs %+v", r, refs[0])
		}
	}
	if !strings.HasPrefix(refs[0].Logical, "gen/codeshot.") || !strings.HasSuffix(refs[0].Logical, ".png") || !strings.HasPrefix(refs[0].Integrity, "sha384-") {
		t.Fatalf("ref = %+v", refs[0])
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("want exactly one file, got %d", len(entries))
	}
	ctx := crest.WithAssetResolver(context.Background(), s)
	if got, want := crest.AssetURL(ctx, refs[0].Logical), "/assets/"+entries[0].Name(); got != want {
		t.Fatalf("AssetURL = %q, want %q", got, want)
	}
}

func TestInlineSink(t *testing.T) {
	s := InlineSink(8)
	r, err := s.Emit(context.Background(), "icon", "svg", []byte("<svg/>"))
	if err != nil || r.Logical != "data:image/svg+xml;base64,PHN2Zy8+" {
		t.Fatalf("ref = %+v, err = %v", r, err)
	}
	if crest.AssetURL(context.Background(), r.Logical) != r.Logical {
		t.Fatal("data: URIs must pass through AssetURL")
	}
	if _, err := s.Emit(context.Background(), "icon", "svg", []byte("too large for it")); err == nil {
		t.Fatal("want over-limit error")
	}
}

func TestFileCacheDedupAndDisk(t *testing.T) {
	dir := t.TempDir()
	var runs atomic.Int32
	gate := make(chan struct{})
	fn := func(context.Context) ([]byte, error) {
		runs.Add(1)
		<-gate
		return []byte("out"), nil
	}
	c := FileCache(dir)
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b, err := c.Do(context.Background(), "abcdef", fn); err != nil || string(b) != "out" {
				t.Errorf("Do = %q, %v", b, err)
			}
		}()
	}
	for runs.Load() == 0 {
		runtime.Gosched()
	}
	close(gate)
	wg.Wait()
	if runs.Load() != 1 {
		t.Fatalf("fn ran %d times, want 1", runs.Load())
	}
	fresh := FileCache(dir)
	b, err := fresh.Do(context.Background(), "abcdef", func(context.Context) ([]byte, error) {
		t.Fatal("disk hit expected")
		return nil, nil
	})
	if err != nil || string(b) != "out" {
		t.Fatalf("disk Do = %q, %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ab", "abcdef")); err != nil {
		t.Fatal(err)
	}
}

func TestKeyOfIgnoresAttrOrderAndDynamicAttrs(t *testing.T) {
	spec := ElementSpec{Tag: "CodeShot", Version: "1"}
	a := &ast.Element{Tag: "CodeShot", RawBody: "x", Attrs: []*ast.Attribute{ast.Attr("lang", "go"), ast.Attr("theme", "d")}}
	b := &ast.Element{Tag: "CodeShot", RawBody: "x", Attrs: []*ast.Attribute{ast.Attr("theme", "d"), ast.ExprAttr("alt", "v.Alt"), ast.Attr("lang", "go")}}
	if KeyOf(spec, a) != KeyOf(spec, b) {
		t.Fatal("key depends on attribute order or dynamic attributes")
	}
	if KeyOf(spec, a) == KeyOf(ElementSpec{Tag: "CodeShot", Version: "2"}, a) {
		t.Fatal("key ignores Version")
	}
	if KeyOf(spec, a) == KeyOf(spec, a, []byte("opt")) {
		t.Fatal("key ignores extra bytes")
	}
}

func TestDedent(t *testing.T) {
	got := Dedent("\n\t\tfunc main() {\n\t\t\tx()\n\t\t}\n\t")
	if want := "func main() {\n\tx()\n}"; got != want {
		t.Fatalf("Dedent = %q, want %q", got, want)
	}
}

func TestImageSize(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 7, 3)))
	if w, h, err := ImageSize("png", b.Bytes()); err != nil || w != 7 || h != 3 {
		t.Fatalf("png = %d x %d, %v", w, h, err)
	}
	if w, h, err := ImageSize("svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 16"></svg>`)); err != nil || w != 24 || h != 16 {
		t.Fatalf("svg = %d x %d, %v", w, h, err)
	}
}
