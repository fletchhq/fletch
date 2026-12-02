// Package sizecheck measures the Live runtime as browsers fetch it in
// production: esbuild-minified, then brotli at best compression. It is a
// separate module so the live module keeps no build-tool dependencies; the
// live/client tests check the size it records in runtime.size.
package sizecheck

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/evanw/esbuild/pkg/api"
)

var update = flag.Bool("update", false, "rewrite ../runtime.size")

func TestRecordedRuntimeSize(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "runtime.js"))
	if err != nil {
		t.Fatal(err)
	}
	res := api.Transform(string(src), api.TransformOptions{
		Loader:            api.LoaderJS,
		Format:            api.FormatESModule,
		Target:            api.ES2020,
		MinifyWhitespace:  true,
		MinifyIdentifiers: true,
		MinifySyntax:      true,
	})
	if len(res.Errors) > 0 {
		t.Fatalf("esbuild: %v", res.Errors[0].Text)
	}
	var b bytes.Buffer
	w := brotli.NewWriterLevel(&b, brotli.BestCompression)
	w.Write(res.Code)
	w.Close()
	sum := sha256.Sum256(src)
	want := fmt.Sprintf("%s %d\n", hex.EncodeToString(sum[:]), b.Len())
	t.Logf("runtime.js: %d bytes, minified %d, brotli %d", len(src), len(res.Code), b.Len())
	path := filepath.Join("..", "runtime.size")
	if *update {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(path)
	if string(got) != want {
		t.Fatalf("runtime.size is %q, measured %q: run go test -update in live/client/sizecheck", got, want)
	}
}
