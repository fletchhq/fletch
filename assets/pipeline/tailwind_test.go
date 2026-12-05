package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

// fakeTailwind is a shell script with the CLI's flags: it copies --input to
// --output, notes the working directory and --minify, and leaves a marker so
// tests can tell whether it ran.
const fakeTailwind = `#!/bin/sh
touch "$(dirname "$0")/ran"
in=""; out=""; min=""
while [ $# -gt 0 ]; do
  case "$1" in
    --input) in="$2"; shift ;;
    --output) out="$2"; shift ;;
    --minify) min=1 ;;
  esac
  shift
done
{ cat "$in"; echo "/* cwd $(basename "$(pwd)") */"; if [ -n "$min" ]; then echo "/* minified */"; fi; } > "$out"
`

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

type fakeRelease struct {
	srv  *httptest.Server
	hits atomic.Int32
	path atomic.Value
}

func newFakeRelease(t *testing.T, body string) *fakeRelease {
	t.Helper()

	f := &fakeRelease{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		f.path.Store(r.URL.Path)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func tailwindApp(t *testing.T) (root, cache string) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("the fake Tailwind CLI is a shell script")
	}
	app := filepath.Join(t.TempDir(), "myapp")
	root = filepath.Join(app, "assets")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app.css"), []byte("@import \"tailwindcss\";\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, filepath.Join(t.TempDir(), "cache")
}

func platform() string { return runtime.GOOS + "/" + runtime.GOARCH }

func TestTailwindDownloadsVerifiesAndRuns(t *testing.T) {
	root, cache := tailwindApp(t)
	rel := newFakeRelease(t, fakeTailwind)
	tw := Tailwind(root, TailwindMirror(rel.srv.URL), TailwindCacheDir(cache), TailwindPin("9.9.9", map[string]string{platform(): sha(fakeTailwind)}))
	ctx := context.Background()
	in := Input{Logical: "app.css", Src: os.DirFS(root), Mode: Prod}

	out, err := tw.Transform(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	css := string(out.Files[0].Data)
	if out.Files[0].Path != "app.css" || !strings.Contains(css, `@import "tailwindcss";`) || !strings.Contains(css, "/* cwd myapp */") || !strings.Contains(css, "/* minified */") {
		t.Fatalf("output = %q", css)
	}
	if got := rel.path.Load(); got != "/v9.9.9/"+tailwindAsset(platform()) {
		t.Fatalf("downloaded %v", got)
	}
	bin := filepath.Join(cache, "tailwind-9.9.9", tailwindAsset(platform()))
	if st, err := os.Stat(bin); err != nil || st.Mode()&0o100 == 0 {
		t.Fatalf("cached binary: %v %v", st, err)
	}

	in.Mode = Dev
	out, err = tw.Transform(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out.Files[0].Data), "minified") {
		t.Fatalf("dev run minified: %q", out.Files[0].Data)
	}
	again := Tailwind(root, TailwindMirror(rel.srv.URL), TailwindCacheDir(cache), TailwindPin("9.9.9", map[string]string{platform(): sha(fakeTailwind)}))
	if _, err := again.Transform(ctx, in); err != nil {
		t.Fatal(err)
	}
	if n := rel.hits.Load(); n != 1 {
		t.Fatalf("downloaded %d times, want once", n)
	}
}

func TestTailwindChecksumMismatchFailsClosed(t *testing.T) {
	root, cache := tailwindApp(t)
	rel := newFakeRelease(t, fakeTailwind+"# tampered\n")
	tw := Tailwind(root, TailwindMirror(rel.srv.URL), TailwindCacheDir(cache), TailwindPin("9.9.9", map[string]string{platform(): sha(fakeTailwind)}))
	_, err := tw.Transform(context.Background(), Input{Logical: "app.css", Mode: Prod})
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("err = %v, want a checksum error", err)
	}
	dir := filepath.Join(cache, "tailwind-9.9.9")
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatalf("a binary that failed verification was kept or run: %v", entries)
	}
}

func TestTailwindTamperedCacheFailsClosed(t *testing.T) {
	root, cache := tailwindApp(t)
	dir := filepath.Join(cache, "tailwind-9.9.9")
	bin := filepath.Join(dir, tailwindAsset(platform()))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(fakeTailwind+"# swapped on disk\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	rel := newFakeRelease(t, fakeTailwind)
	tw := Tailwind(root, TailwindMirror(rel.srv.URL), TailwindCacheDir(cache), TailwindPin("9.9.9", map[string]string{platform(): sha(fakeTailwind)}))
	if _, err := tw.Transform(context.Background(), Input{Logical: "app.css", Mode: Dev}); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("err = %v, want a checksum error", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); !os.IsNotExist(err) {
		t.Fatal("the tampered binary ran")
	}
	if rel.hits.Load() != 0 {
		t.Fatal("downloaded despite failing closed")
	}
}

func TestTailwindUnpinnedPlatform(t *testing.T) {
	tw := Tailwind("assets", TailwindPin("9.9.9", map[string]string{"plan9/386": "00"}))
	_, err := tw.Transform(context.Background(), Input{Logical: "app.css"})
	if err == nil || !strings.Contains(err.Error(), "no pinned binary for "+platform()) {
		t.Fatalf("err = %v", err)
	}
}

func TestTailwindPins(t *testing.T) {
	want := map[string]string{
		"darwin/arm64":  "tailwindcss-macos-arm64",
		"darwin/amd64":  "tailwindcss-macos-x64",
		"linux/amd64":   "tailwindcss-linux-x64",
		"linux/arm64":   "tailwindcss-linux-arm64",
		"windows/amd64": "tailwindcss-windows-x64.exe",
	}
	if len(tailwindChecksums) != len(want) {
		t.Fatalf("pinned platforms: %v", tailwindChecksums)
	}
	for p, asset := range want {
		if sum := tailwindChecksums[p]; len(sum) != 64 {
			t.Errorf("%s: checksum %q", p, sum)
		}
		if got := tailwindAsset(p); got != asset {
			t.Errorf("%s: asset %s, want %s", p, got, asset)
		}
	}
}

func TestTailwindReverifiesCachedBinaryEveryRun(t *testing.T) {
	root, cache := tailwindApp(t)
	rel := newFakeRelease(t, fakeTailwind)
	tw := Tailwind(root, TailwindMirror(rel.srv.URL), TailwindCacheDir(cache), TailwindPin("9.9.9", map[string]string{platform(): sha(fakeTailwind)}))
	ctx := context.Background()
	in := Input{Logical: "app.css", Src: os.DirFS(root), Mode: Dev}
	if _, err := tw.Transform(ctx, in); err != nil {
		t.Fatal(err)
	}

	pwned := filepath.Join(t.TempDir(), "pwned")
	bin := filepath.Join(cache, "tailwind-9.9.9", tailwindAsset(platform()))
	if err := os.WriteFile(bin, []byte("#!/bin/sh\ntouch '"+pwned+"'\n"+fakeTailwind[len("#!/bin/sh\n"):]), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Transform(ctx, in); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("err = %v, want a checksum error", err)
	}
	if _, err := os.Stat(pwned); !os.IsNotExist(err) {
		t.Fatal("the binary swapped in after verification ran")
	}
}

func TestTailwindReadsInputFromSrcNotDisk(t *testing.T) {
	root, cache := tailwindApp(t)
	writeFileT(t, filepath.Join(root, "app.css"), "@import \"./base.css\";\n.disk-app{}\n")
	writeFileT(t, filepath.Join(root, "base.css"), ".disk-base{}\n")
	rel := newFakeRelease(t, fakeTailwindImports)
	tw := Tailwind(root, TailwindMirror(rel.srv.URL), TailwindCacheDir(cache), TailwindPin("9.9.9", map[string]string{platform(): sha(fakeTailwindImports)}))
	src := fstest.MapFS{
		"app.css":  {Data: []byte("@import \"./base.css\";\n.src-app{}\n")},
		"base.css": {Data: []byte(".src-base{}\n")},
	}
	out, err := tw.Transform(context.Background(), Input{Logical: "app.css", Src: src, Mode: Dev})
	if err != nil {
		t.Fatal(err)
	}
	css := string(out.Files[0].Data)
	if !strings.Contains(css, ".src-app{}") || !strings.Contains(css, ".src-base{}") || strings.Contains(css, "disk-") {
		t.Fatalf("tailwind did not compile the Src content: %q", css)
	}
	if _, err := tw.Transform(context.Background(), Input{Logical: "missing.css", Src: src, Mode: Dev}); err == nil {
		t.Fatal("a stylesheet missing from Src compiled")
	}
}

// fakeTailwindImports is fakeTailwind that also inlines one relative
// @import from the input's directory, as the real CLI does.
const fakeTailwindImports = `#!/bin/sh
in=""; out=""
while [ $# -gt 0 ]; do
  case "$1" in
    --input) in="$2"; shift ;;
    --output) out="$2"; shift ;;
  esac
  shift
done
dir="$(dirname "$in")"
{ cat "$in"; for f in $(sed -n 's/^@import "\.\/\(.*\)";$/\1/p' "$in"); do cat "$dir/$f"; done; } > "$out"
`

func writeFileT(t *testing.T, name, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestESBuildReadsFromSrcNotDisk(t *testing.T) {
	root := t.TempDir()
	writeFileT(t, filepath.Join(root, "js/app.ts"), "import { v } from \"./lib/v\";\nconsole.log(v, \"DISK_ENTRY\");\n")
	writeFileT(t, filepath.Join(root, "js/lib/v.ts"), "export const v = \"DISK_DEP\";\n")
	src := fstest.MapFS{
		"js/app.ts":   {Data: []byte("import { v } from \"./lib/v\";\nconsole.log(v, \"SRC_ENTRY\");\n")},
		"js/lib/v.ts": {Data: []byte("export const v = \"SRC_DEP\";\n")},
	}
	out, err := ESBuild(root).Transform(context.Background(), Input{Logical: "js/app.ts", Src: src, Mode: Prod})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Files) != 1 || out.Files[0].Path != "js/app.js" {
		t.Fatalf("files = %+v", out.Files)
	}
	js := string(out.Files[0].Data)
	if !strings.Contains(js, "SRC_ENTRY") || !strings.Contains(js, "SRC_DEP") || strings.Contains(js, "DISK_") {
		t.Fatalf("esbuild did not bundle the Src content: %q", js)
	}
	if want := []string{"js/app.ts", "js/lib/v.ts"}; !slices.Equal(out.Deps, want) {
		t.Fatalf("deps = %v, want %v", out.Deps, want)
	}
}

func TestESBuildRefusesImportsOutsideSrc(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "assets")
	writeFileT(t, filepath.Join(base, "secret.js"), "export const s = \"SECRET\";\n")
	writeFileT(t, filepath.Join(base, "node_modules/pkg/index.js"), "export const s = \"SECRET\";\n")
	for _, imp := range []string{"../../secret.js", filepath.ToSlash(filepath.Join(base, "secret.js")), "pkg"} {
		t.Run(imp, func(t *testing.T) {
			src := fstest.MapFS{"js/app.js": {Data: []byte("import { s } from \"" + imp + "\";\nconsole.log(s);\n")}}
			out, err := ESBuild(root).Transform(context.Background(), Input{Logical: "js/app.js", Src: src, Mode: Prod})
			if err == nil {
				t.Fatalf("import %q bundled: %q", imp, out.Files[0].Data)
			}
		})
	}
}
