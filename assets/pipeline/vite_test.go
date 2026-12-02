package pipeline_test

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/assets/pipeline"
)

var (
	fakeMainJS  = "export const greeting = 'hello';\n" + strings.Repeat("console.log(greeting);\n", 40)
	fakeMainCSS = strings.Repeat("body{color:red}\n", 40)
)

const fakeViteManifest = `{
  "src/main.ts": {"file": "assets/main-AbC1.js", "src": "src/main.ts", "isEntry": true, "css": ["assets/main-DeF2.css"]},
  "src/logo.png": {"file": "assets/logo-XyZ9.png", "src": "src/logo.png"}
}`

// TestFakeVite is not a test: the Vite pipeline tests run the test binary
// as their vite command, so they need no Node or Vite.
func TestFakeVite(t *testing.T) {
	mode := os.Getenv("FLETCH_FAKE_VITE")
	if mode == "" {
		t.Skip("helper process for the Vite pipeline tests")
	}
	if err := fakeVite(mode, flag.Args()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func fakeVite(mode string, args []string) error {
	if mode == "fail" {
		return fmt.Errorf("[vite] Rollup failed to resolve import \"missing\"")
	}
	i := slices.Index(args, "--outDir")
	if i < 0 || i+1 >= len(args) {
		return fmt.Errorf("no --outDir in %q", args)
	}
	out := args[i+1]
	cwd, _ := os.Getwd()
	log := strings.Join(append([]string{cwd}, args...), "\n")
	files := map[string]string{
		"assets/main-AbC1.js":  fakeMainJS,
		"assets/main-DeF2.css": fakeMainCSS,
		"assets/logo-XyZ9.png": "PNG",
		"favicon.ico":          "public dir",
		".vite/manifest.json":  fakeViteManifest,
	}
	if mode == "missing" {
		delete(files, "assets/main-DeF2.css")
	}
	if err := os.WriteFile(os.Getenv("FLETCH_FAKE_VITE_LOG"), []byte(log), 0o644); err != nil {
		return err
	}
	for name, data := range files {
		p := filepath.Join(out, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func fakeVitePipeline(t *testing.T, mode string) (root string, p *pipeline.VitePipeline) {
	t.Helper()
	t.Setenv("FLETCH_FAKE_VITE", mode)
	t.Setenv("FLETCH_FAKE_VITE_LOG", filepath.Join(t.TempDir(), "fake-vite.log"))
	root = filepath.Join(t.TempDir(), "web")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	return root, pipeline.NewVite(root, pipeline.ViteCommand(os.Args[0], "-test.run=^TestFakeVite$", "--"))
}

func sha384(s string) string {
	sum := sha512.Sum384([]byte(s))
	return "sha384-" + base64.StdEncoding.EncodeToString(sum[:])
}

func TestViteBuild(t *testing.T) {
	root, p := fakeVitePipeline(t, "ok")
	ctx := context.Background()
	icon, err := p.Emit(ctx, "icons", "svg", []byte("<svg/>"))
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "dist")
	m, err := p.Build(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}

	log, err := os.ReadFile(os.Getenv("FLETCH_FAKE_VITE_LOG"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(log), "\n")
	wantRoot, _ := filepath.EvalSymlinks(root)
	gotRoot, _ := filepath.EvalSymlinks(lines[0])
	if gotRoot != wantRoot {
		t.Fatalf("vite ran in %q, want %q", lines[0], root)
	}
	args := strings.Join(lines[1:], " ")
	if want := "--emptyOutDir --manifest --base / --assetsDir assets"; !strings.Contains(args, want) {
		t.Fatalf("vite args %q lack %q", args, want)
	}

	main := m.Entries["src/main.ts"]
	if main.URL != "/assets/main-AbC1.js" || main.Integrity != sha384(fakeMainJS) || main.Logical != "src/main.ts" {
		t.Fatalf("src/main.ts = %+v", main)
	}
	if css := m.Entries["assets/main-DeF2.css"]; css.URL != "/assets/main-DeF2.css" || css.Integrity != sha384(fakeMainCSS) {
		t.Fatalf("css = %+v", css)
	}
	if gen := m.Entries[icon.Logical]; gen.URL != icon.URL || gen.Integrity != icon.Integrity {
		t.Fatalf("plugin artifact = %+v, Emit gave %+v", gen, icon)
	}
	for _, name := range []string{"main-AbC1.js", "main-AbC1.js.br", "main-AbC1.js.gz", "main-DeF2.css.br", "logo-XyZ9.png", icon.Logical, assets.ManifestFile} {
		if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(name))); err != nil {
			t.Fatalf("missing %s: %v", name, err)
		}
	}
	for _, name := range []string{"favicon.ico", "logo-XyZ9.png.gz", "assets"} {
		if _, err := os.Stat(filepath.Join(dst, name)); err == nil {
			t.Fatalf("%s should not be in the output", name)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dst, assets.ViteManifestFile)); err != nil || string(raw) != fakeViteManifest {
		t.Fatalf("vite manifest copy = %q, %v", raw, err)
	}

	r := assets.Vite(assets.ViteManifest(os.DirFS(dst)))
	tags, err := r.Tags(ctx, "src/main.ts")
	want := `<link rel="stylesheet" href="/assets/main-DeF2.css" integrity="` + sha384(fakeMainCSS) + `">` + "\n" +
		`<script type="module" src="/assets/main-AbC1.js" integrity="` + sha384(fakeMainJS) + `"></script>`
	if err != nil || string(tags) != want {
		t.Fatalf("runtime Tags = %q, %v", tags, err)
	}
	req := httptest.NewRequest("GET", "/assets/main-AbC1.js", nil)
	req.Header.Set("Accept-Encoding", "br")
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("runtime handler: %d %q", rec.Code, rec.Header().Get("Content-Encoding"))
	}
}

func TestViteBuildFailure(t *testing.T) {
	_, p := fakeVitePipeline(t, "fail")
	_, err := p.Build(context.Background(), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), `failed to resolve import "missing"`) {
		t.Fatalf("err = %v, want vite's stderr", err)
	}
}

func TestViteBuildManifestNamesMissingFile(t *testing.T) {
	_, p := fakeVitePipeline(t, "missing")
	dst := t.TempDir()
	_, err := p.Build(context.Background(), dst)
	if err == nil || !strings.Contains(err.Error(), "assets/main-DeF2.css") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, assets.ManifestFile)); err == nil {
		t.Fatal("manifest.json written for a failed build")
	}
}

func TestViteBuildWithoutVite(t *testing.T) {
	t.Setenv("PATH", "")
	_, err := pipeline.NewVite(t.TempDir()).Build(context.Background(), t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "vite build") {
		t.Fatalf("err = %v", err)
	}
}

func TestViteDevHandler(t *testing.T) {
	var gotPath string
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Write([]byte("vite"))
	}))
	defer dev.Close()
	p := pipeline.NewVite(t.TempDir(), pipeline.ViteDevServer(dev.URL))
	rec := httptest.NewRecorder()
	p.DevHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/assets/src/main.ts", nil))
	if rec.Body.String() != "vite" || gotPath != "/assets/src/main.ts" {
		t.Fatalf("proxy: %q %q", rec.Body.String(), gotPath)
	}
	if events, err := p.Changed(context.Background(), []string{"src/main.ts"}); err != nil || events != nil {
		t.Fatalf("Changed = %v, %v", events, err)
	}
}
