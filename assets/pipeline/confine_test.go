package pipeline_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/evanw/esbuild/pkg/api"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/assets/pipeline"
)

// fixedOutput ignores its input and returns one file at path.
type fixedOutput struct{ path string }

func (fixedOutput) Name() string              { return "fixed" }
func (fixedOutput) Match(logical string) bool { return logical == "trigger.txt" }
func (f fixedOutput) Transform(context.Context, pipeline.Input) (pipeline.Output, error) {
	return pipeline.Output{Files: []pipeline.File{{Path: f.path, Data: []byte("PAYLOAD")}}}, nil
}

func TestBuildRejectsOutputsOutsideDst(t *testing.T) {
	for _, out := range []string{"../escape.txt", "a/../../escape.txt", "/abs/escape.txt", "", ".", "a//b.txt", "./a.txt"} {
		t.Run(out, func(t *testing.T) {
			base := t.TempDir()
			root := filepath.Join(base, "assets")
			writeTree(t, root, map[string]string{"trigger.txt": "x"})
			dst := filepath.Join(base, "public", "assets")
			p := pipeline.New(root, pipeline.WithTransformers(fixedOutput{out}))
			if _, err := p.Build(context.Background(), dst); err == nil {
				t.Fatalf("Build accepted output path %q", out)
			}
			assertNoPayloadOutside(t, base, dst)
		})
	}
}

func TestBuildDoesNotFollowSymlinksOutOfDst(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "assets")
	writeTree(t, root, map[string]string{"trigger.txt": "x"})
	dst := filepath.Join(base, "public")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dst, "js")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	p := pipeline.New(root, pipeline.WithTransformers(fixedOutput{"js/app.js"}))
	if _, err := p.Build(context.Background(), dst); err == nil {
		t.Fatal("Build wrote through a symlink that leaves dst")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("Build wrote outside dst: %v", entries)
	}
}

func assertNoPayloadOutside(t *testing.T, base, dst string) {
	t.Helper()
	if err := filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || strings.HasPrefix(p, dst+string(filepath.Separator)) {
			return nil
		}
		if b, _ := os.ReadFile(p); string(b) == "PAYLOAD" {
			t.Errorf("Build wrote %s outside dst", p)
		}
		return nil
	}); err != nil {
		t.Fatalf("filepath.WalkDir: %v", err)
	}
}

func TestDevBuildDoesNotReadThroughEscapingSymlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "assets")
	writeTree(t, root, map[string]string{"ok.css": "body{}"})
	secret := filepath.Join(base, "secret.css")
	if err := os.WriteFile(secret, []byte("SECRET-OUTSIDE-ROOT"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(root, "leak.css")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	devDir := filepath.Join(base, ".fletch", "dev", "assets")
	p := pipeline.New(root, pipeline.WithTransformers(plainCSS{}), pipeline.WithDevDir(devDir))

	rec := httptest.NewRecorder()
	p.DevHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/assets/leak.css", nil))
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), "SECRET") {
		t.Fatalf("dev handler served a file outside root: %d %q", rec.Code, rec.Body.String())
	}
	if b, err := os.ReadFile(filepath.Join(devDir, "leak.css")); err == nil {
		t.Fatalf("dev build copied a file outside root into the dev dir: %q", b)
	}
	rec = httptest.NewRecorder()
	p.DevHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/assets/ok.css", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "body{}" {
		t.Fatalf("ok.css: %d %q", rec.Code, rec.Body.String())
	}
}

func TestDevBuildDoesNotWriteThroughEscapingSymlink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "assets")
	writeTree(t, root, map[string]string{"css/app.css": "body{}"})
	devDir := filepath.Join(base, ".fletch", "dev", "assets")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{devDir, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(devDir, "css")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	p := pipeline.New(root, pipeline.WithTransformers(plainCSS{}), pipeline.WithDevDir(devDir))
	if _, err := p.Changed(context.Background(), []string{"css/app.css"}); err == nil {
		t.Fatal("dev build wrote through a symlink that leaves the dev dir")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("dev build wrote outside the dev dir: %v", entries)
	}
}

func TestBuildCSSTokenizesURLs(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "assets")
	writeTree(t, root, map[string]string{
		"photo.png":   "PNG-1",
		"photo#1.png": "PNG-2",
		"app.css": `.upper{background:URL(photo.png)}
.str{content:"url(photo.png)"}
.single{content:'x url(photo.png) y'}
/* url(photo.png) */
.hash{background:url(photo%231.png)}
.quoted{background:url( "photo%231.png" )}
.ident{background:myurl(photo.png)}
`,
	})
	dst := filepath.Join(base, "public")
	m, err := pipeline.New(root, pipeline.WithTransformers(plainCSS{})).Build(context.Background(), dst)
	if err != nil {
		t.Fatal(err)
	}
	photo, hash := m.Entries["photo.png"].URL, m.Entries["photo#1.png"].URL
	if !regexp.MustCompile(`^/assets/photo%231\.[0-9a-f]{8}\.png$`).MatchString(hash) {
		t.Fatalf("photo#1.png URL = %q, want its # percent-encoded", hash)
	}
	cssURL := m.Entries["app.css"].URL
	css := string(read(t, filepath.Join(dst, strings.TrimPrefix(cssURL, "/assets/"))))
	for _, want := range []string{
		`.upper{background:url("` + photo + `")}`,
		`.str{content:"url(photo.png)"}`,
		`.single{content:'x url(photo.png) y'}`,
		`/* url(photo.png) */`,
		`.hash{background:url("` + hash + `")}`,
		`.quoted{background:url("` + hash + `")}`,
		`.ident{background:myurl(photo.png)}`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("CSS lacks %s:\n%s", want, css)
		}
	}

	loaded, err := assets.ReadManifest(os.DirFS(dst))
	if err != nil {
		t.Fatal(err)
	}
	r := assets.NewFSResolver(os.DirFS(dst), loaded)
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", hash, nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "PNG-2" {
		t.Fatalf("GET %s = %d %q", hash, rec.Code, rec.Body.String())
	}
}

func TestBuildCSSRewriteEscapesQuotes(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "assets")
	writeTree(t, root, map[string]string{
		"photo.png": "PNG",
		"app.css":   `.q{background:URL('photo.png?v="blue"')}` + "\n",
	})
	dst := filepath.Join(base, "public")
	m, err := pipeline.New(root, pipeline.WithTransformers(plainCSS{})).Build(context.Background(), dst)
	if err != nil {
		t.Fatal(err)
	}
	css := string(read(t, filepath.Join(dst, strings.TrimPrefix(m.Entries["app.css"].URL, "/assets/"))))
	want := `.q{background:url("` + m.Entries["photo.png"].URL + `?v=\"blue\"")}`
	if !strings.Contains(css, want) {
		t.Fatalf("CSS lacks %s:\n%s", want, css)
	}
	res := api.Transform(css, api.TransformOptions{Loader: api.LoaderCSS, LogLevel: api.LogLevelSilent})
	if len(res.Errors)+len(res.Warnings) > 0 {
		t.Fatalf("rewritten CSS is invalid: %+v %+v\n%s", res.Errors, res.Warnings, css)
	}
	if !strings.Contains(string(res.Code), `url('`+m.Entries["photo.png"].URL+`?v="blue"')`) {
		t.Fatalf("CSS parser read a different URL: %s", res.Code)
	}
}
