package pipeline_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"

	"github.com/fletchhq/fletch/assets"
	"github.com/fletchhq/fletch/assets/pipeline"
)

// plainCSS stands in for Tailwind so Build runs without downloading it.
type plainCSS struct{}

func (plainCSS) Name() string              { return "plaincss" }
func (plainCSS) Match(logical string) bool { return filepath.Ext(logical) == ".css" }
func (plainCSS) Transform(ctx context.Context, in pipeline.Input) (pipeline.Output, error) {
	return pipeline.Copy().Transform(ctx, in)
}

const appCSS = `body{background:url(img/bg.png)}
.a{background:url("/assets/img/bg.png?v=1#frag")}
.b{background:url('../assets/img/bg.png')}
.c{background:url(data:image/png;base64,AAAA)}
.d{background:url(https://cdn.example.com/x.png)}
.e{background:url(missing.png)}
` + "/* padding so compression wins */ /* padding so compression wins */ /* padding so compression wins */\n"

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, data := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newApp(t *testing.T) (root string, p *pipeline.Default) {
	t.Helper()
	app := t.TempDir()
	root = filepath.Join(app, "assets")
	writeTree(t, root, map[string]string{
		"app.css":           appCSS,
		"img/bg.png":        "\x89PNG-not-really",
		"js/app.ts":         "import { greet } from \"./lib/greet\";\nconsole.log(greet(\"fletch\"));\n",
		"js/lib/greet.ts":   "export function greet(n: string): string { return \"hello \" + n; }\nexport function unused(): string { return \"UNUSED_MARKER\"; }\n",
		".hidden":           "skip me",
		"static/robots.txt": "User-agent: *\n",
	})
	return root, pipeline.New(root, pipeline.WithTransformers(plainCSS{}), pipeline.WithDevDir(filepath.Join(app, ".fletch", "dev", "assets")))
}

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBuild(t *testing.T) {
	root, p := newApp(t)
	ctx := context.Background()
	shot := []byte("PNG-codeshot-bytes")
	emitted, err := p.Emit(ctx, "codeshot", "png", shot)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := p.Emit(ctx, "codeshot", ".png", shot); again != emitted {
		t.Fatalf("Emit is not idempotent: %+v vs %+v", again, emitted)
	}
	if !regexp.MustCompile(`^gen/codeshot\.[0-9a-f]{8}\.png$`).MatchString(emitted.Logical) || emitted.URL != "/assets/"+emitted.Logical {
		t.Fatalf("Emit = %+v", emitted)
	}
	if !bytes.Equal(read(t, filepath.Join(root, filepath.FromSlash(emitted.Logical))), shot) {
		t.Fatal("Emit did not write the artifact under gen/")
	}
	for _, bad := range [][2]string{{"../x", "png"}, {"a/b", "png"}, {"ok", "p/ng"}, {"", "png"}} {
		if _, err := p.Emit(ctx, bad[0], bad[1], shot); err == nil {
			t.Errorf("Emit(%q, %q) accepted", bad[0], bad[1])
		}
	}

	dst := t.TempDir()
	m, err := p.Build(ctx, dst)
	if err != nil {
		t.Fatal(err)
	}
	var logicals []string
	for k := range m.Entries {
		logicals = append(logicals, k)
	}
	for _, want := range []string{"app.css", "img/bg.png", "js/app.js", "static/robots.txt", emitted.Logical} {
		if _, ok := m.Entries[want]; !ok {
			t.Errorf("manifest lacks %s; has %v", want, logicals)
		}
	}
	if len(m.Entries) != 5 {
		t.Errorf("manifest has %v; want no TS sources, modules, or dotfiles", logicals)
	}
	if m.Entries[emitted.Logical].URL != emitted.URL {
		t.Errorf("generated artifact was re-fingerprinted: %+v", m.Entries[emitted.Logical])
	}

	fp := regexp.MustCompile(`^/assets/(.+)\.([0-9a-f]{8})(\.[a-z]+)$`)
	for logical, a := range m.Entries {
		data := read(t, filepath.Join(dst, filepath.FromSlash(strings.TrimPrefix(a.URL, "/assets/"))))
		sum384 := sha512.Sum384(data)
		if a.Integrity != "sha384-"+base64.StdEncoding.EncodeToString(sum384[:]) {
			t.Errorf("%s: SRI %s does not match the written file", logical, a.Integrity)
		}
		if strings.HasPrefix(logical, "gen/") {
			continue
		}
		sub := fp.FindStringSubmatch(a.URL)
		sum := sha256.Sum256(data)
		if sub == nil || sub[2] != hex.EncodeToString(sum[:4]) {
			t.Errorf("%s: URL %s is not name.<sha8>.ext of its content", logical, a.URL)
		}
	}

	bg := m.Entries["img/bg.png"].URL
	css := string(read(t, filepath.Join(dst, strings.TrimPrefix(m.Entries["app.css"].URL, "/assets/"))))
	for _, want := range []string{
		`body{background:url("` + bg + `")}`,
		`.a{background:url("` + bg + `?v=1#frag")}`,
		`.c{background:url(data:image/png;base64,AAAA)}`,
		`.d{background:url(https://cdn.example.com/x.png)}`,
		`.e{background:url(missing.png)}`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("CSS lacks %s:\n%s", want, css)
		}
	}
	if !strings.Contains(css, `.b{background:url('../assets/img/bg.png')}`) {
		t.Errorf("a reference outside the assets root was rewritten:\n%s", css)
	}

	js := string(read(t, filepath.Join(dst, strings.TrimPrefix(m.Entries["js/app.js"].URL, "/assets/"))))
	if !strings.Contains(js, "hello ") || strings.Contains(js, "UNUSED_MARKER") || strings.Contains(js, "\n  ") {
		t.Errorf("JS is not a minified, tree-shaken bundle:\n%s", js)
	}

	cssFile := filepath.Join(dst, strings.TrimPrefix(m.Entries["app.css"].URL, "/assets/"))
	br := brotli.NewReader(bytes.NewReader(read(t, cssFile+".br")))
	if b, _ := io.ReadAll(br); string(b) != css {
		t.Error(".br sibling does not decode to the CSS")
	}
	zr, err := gzip.NewReader(bytes.NewReader(read(t, cssFile+".gz")))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != css {
		t.Error(".gz sibling does not decode to the CSS")
	}
	if _, err := os.Stat(filepath.Join(dst, strings.TrimPrefix(bg, "/assets/")+".br")); !os.IsNotExist(err) {
		t.Error("an image got a .br sibling")
	}

	loaded, err := assets.ReadManifest(os.DirFS(dst))
	if err != nil {
		t.Fatal(err)
	}
	r := assets.NewFSResolver(os.DirFS(dst), loaded, assets.WithCDN("https://cdn.example.com"))
	a, err := r.Resolve(ctx, "app.css")
	if err != nil || a.URL != "https://cdn.example.com"+m.Entries["app.css"].URL {
		t.Fatalf("Resolve = %+v, %v", a, err)
	}
	req := httptest.NewRequest("GET", m.Entries["app.css"].URL, nil)
	req.Header.Set("Accept-Encoding", "gzip, br")
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "br" || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("served %d %v", rec.Code, rec.Header())
	}
}

func TestChangedAndDevHandler(t *testing.T) {
	root, p := newApp(t)
	ctx := context.Background()
	h := p.DevHandler()
	get := func(target string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", target, nil))
		return rec
	}

	rec := get("/assets/js/app.js")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "sourceMappingURL=data:") || rec.Header().Get("Cache-Control") != "no-cache" {
		t.Fatalf("lazy dev build: %d %q", rec.Code, rec.Body.String())
	}
	if rec := get("/assets/img/bg.png"); rec.Code != 200 || rec.Body.String() != "\x89PNG-not-really" {
		t.Fatalf("raw file: %d", rec.Code)
	}
	for _, bad := range []string{"/assets/../go.mod", "/assets/.hidden", "/assets/nope.css", "/other/app.css"} {
		if rec := get(bad); rec.Code != http.StatusNotFound {
			t.Errorf("%s = %d, want 404", bad, rec.Code)
		}
	}

	type want struct {
		kind  pipeline.DevEventKind
		paths string
	}
	check := func(paths []string, wants ...want) {
		t.Helper()
		events, err := p.Changed(ctx, paths)
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != len(wants) {
			t.Fatalf("Changed(%v) = %+v", paths, events)
		}
		for i, w := range wants {
			if events[i].Kind != w.kind || strings.Join(events[i].Paths, ",") != w.paths {
				t.Errorf("Changed(%v)[%d] = %+v, want %+v", paths, i, events[i], w)
			}
		}
	}

	writeTree(t, root, map[string]string{"js/lib/greet.ts": "export function greet(n: string) { return \"changed \" + n; }\n"})
	check([]string{"js/lib/greet.ts"}, want{pipeline.DevReload, "js/app.js"})
	if !strings.Contains(get("/assets/js/app.js").Body.String(), "changed ") {
		t.Error("the entry point was not rebuilt after its import changed")
	}
	check([]string{filepath.Join(root, "app.css")}, want{pipeline.DevCSS, "app.css"})
	check([]string{filepath.Join(filepath.Dir(root), "views", "page.crest")}, want{pipeline.DevCSS, "app.css"})
	check([]string{"img/bg.png"}, want{pipeline.DevReload, "img/bg.png"})
	check([]string{"img/gone.png"}, want{kind: pipeline.DevFull})
	check([]string{filepath.Join(filepath.Dir(root), "main.go")})
}
