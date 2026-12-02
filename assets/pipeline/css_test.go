package pipeline_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/assets/pipeline"
)

func transformCSS(t *testing.T, src fstest.MapFS, logical string, mode pipeline.Mode) (string, error) {
	t.Helper()
	out, err := pipeline.CSSImports().Transform(context.Background(), pipeline.Input{Logical: logical, Src: src, Mode: mode})
	if err != nil {
		return "", err
	}
	return string(out.Files[0].Data), nil
}

func TestCSSImportsInlinesNestedImports(t *testing.T) {
	src := fstest.MapFS{
		"app.css":             {Data: []byte(`@import "./tokens.css";` + "\n" + `@import "base/reset.css";` + "\n.app{color:var(--c)}")},
		"tokens.css":          {Data: []byte(":root{--c:red}")},
		"base/reset.css":      {Data: []byte(`@import "./deep.css";` + "\nbody{margin:0}")},
		"base/deep.css":       {Data: []byte(".deep{padding:0}")},
		"unrelated/other.css": {Data: []byte(".x{}")},
	}
	got, err := transformCSS(t, src, "app.css", pipeline.Dev)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"red", "margin: 0", ".deep", ".app"} {
		if !strings.Contains(got, want) {
			t.Errorf("bundle misses %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "@import") || strings.Contains(got, ".x") {
		t.Errorf("bundle keeps an import or an unrelated file:\n%s", got)
	}
}

func TestCSSImportsKeepsRemoteImports(t *testing.T) {
	src := fstest.MapFS{"app.css": {Data: []byte(`@import url("https://fonts.example.com/f.css");` + "\na{b:c}")}}
	got, err := transformCSS(t, src, "app.css", pipeline.Dev)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "https://fonts.example.com/f.css") {
		t.Errorf("remote import dropped:\n%s", got)
	}
}

func TestCSSImportsCycleIsAnError(t *testing.T) {
	src := fstest.MapFS{
		"a.css": {Data: []byte(`@import "./b.css"; .a{}`)},
		"b.css": {Data: []byte(`@import "./a.css"; .b{}`)},
	}
	done := make(chan struct{})
	var err error
	go func() { _, err = transformCSS(t, src, "a.css", pipeline.Dev); close(done) }()
	<-done
	if err == nil {
		t.Fatal("an @import cycle built without error")
	}
}

func TestCSSImportsRefusesEscapesAndMissing(t *testing.T) {
	src := fstest.MapFS{"app.css": {Data: []byte(`@import "../secret.css";`)}, "b.css": {Data: []byte(`@import "./nope.css";`)}}
	for _, name := range []string{"app.css", "b.css"} {
		if _, err := transformCSS(t, src, name, pipeline.Dev); err == nil {
			t.Errorf("%s built", name)
		}
	}
}

func TestCSSImportsRewritesURLsRelativeToImportedFile(t *testing.T) {
	src := fstest.MapFS{
		"app.css":       {Data: []byte(`@import "./ui/card.css";` + "\n.top{background:url(img/bg.png)}")},
		"ui/card.css":   {Data: []byte(`.card{background:url("./icon.svg?v=1#x")}` + "\n@font-face{src:url(../fonts/f.woff2)}\n.d{background:url(data:image/png;base64,AAAA)}.e{background:url(https://cdn.example.com/x.png)}")},
		"ui/icon.svg":   {Data: []byte("<svg/>")},
		"fonts/f.woff2": {Data: []byte("font")},
		"img/bg.png":    {Data: []byte("png")},
	}
	got, err := transformCSS(t, src, "app.css", pipeline.Dev)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`/ui/icon.svg?v=1#x`, `/fonts/f.woff2`, `/img/bg.png`, "data:image/png;base64,AAAA", "https://cdn.example.com/x.png"} {
		if !strings.Contains(got, want) {
			t.Errorf("bundle misses %q:\n%s", want, got)
		}
	}
}

func TestBuildBundlesAndFingerprintsWithoutTailwind(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	app := t.TempDir()
	root := filepath.Join(app, "assets")
	writeTree(t, root, map[string]string{
		"app.css":     `@import "./ui/card.css";` + "\nbody{margin:0}",
		"ui/card.css": `.card{background:url("./icon.svg")}`,
		"ui/icon.svg": "<svg xmlns='http://www.w3.org/2000/svg'/>",
	})
	for name, opts := range map[string][]pipeline.Option{"default": nil, "WithoutTailwind": {pipeline.WithoutTailwind()}} {
		t.Run(name, func(t *testing.T) {
			dst := filepath.Join(app, "out-"+strings.ReplaceAll(name, " ", ""))
			m, err := pipeline.New(root, opts...).Build(context.Background(), dst)
			if err != nil {
				t.Fatal(err)
			}
			css, ok := m.Entries["app.css"]
			if !ok {
				t.Fatalf("manifest: %v", m.Entries)
			}
			icon := m.Entries["ui/icon.svg"]
			if icon.URL == "" || icon.URL == "/assets/ui/icon.svg" {
				t.Fatalf("icon not fingerprinted: %+v", icon)
			}
			data, err := os.ReadFile(filepath.Join(dst, strings.TrimPrefix(css.URL, "/assets/")))
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), icon.URL) || strings.Contains(string(data), "@import") {
				t.Errorf("bundle not self-contained:\n%s", data)
			}
		})
	}
}
