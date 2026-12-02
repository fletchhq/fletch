package assets

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/fstest"
)

type countingFS struct {
	fs.FS
	opens atomic.Int32
}

func (c *countingFS) Open(name string) (fs.File, error) {
	c.opens.Add(1)
	return c.FS.Open(name)
}

const importMapManifest = `{"entries":{
	"js/app.js":{"url":"/assets/js/app.1a2b3c4d.js","integrity":"sha384-APP"},
	"js/controllers/hello.js":{"url":"/assets/js/controllers/hello.5e6f7a8b.js","integrity":"sha384-HELLO"},
	"vendor/lit.mjs":{"url":"/assets/vendor/lit.0badf00d.mjs"},
	"js/</script><b>.js":{"url":"/assets/js/x.11111111.js?a=1&b=\"2\""},
	"app.css":{"url":"/assets/app.5f2c9e1a.css","integrity":"sha384-CSS"}
}}`

func importMapFS() *countingFS {
	return &countingFS{FS: fstest.MapFS{
		"manifest.json":         {Data: []byte(importMapManifest)},
		"js/app.1a2b3c4d.js":    {Data: []byte("import 'controllers/hello'")},
		"js/app.1a2b3c4d.js.br": {Data: []byte("BR")},
	}}
}

// esc spells out json.Marshal's HTML escaping of <, >, and &.
func esc(s string) string {
	u := `\` + "u00"
	return strings.NewReplacer("<", u+"3c", ">", u+"3e", "&", u+"26").Replace(s)
}

func TestImportMapTag(t *testing.T) {
	fsys := importMapFS()
	r := ImportMap(fsys, WithCDN("https://cdn.example.com"))
	if n := fsys.opens.Load(); n != 0 {
		t.Fatalf("constructor opened %d files", n)
	}
	got, err := r.ImportMapHTML()
	if err != nil {
		t.Fatal(err)
	}
	want := `<script type="importmap">{"imports":{"` + esc("</script><b>") + `":"https://cdn.example.com/assets/js/x.11111111.js?a=1` + esc("&") + `b=\"2\"",` +
		`"app":"https://cdn.example.com/assets/js/app.1a2b3c4d.js",` +
		`"controllers/hello":"https://cdn.example.com/assets/js/controllers/hello.5e6f7a8b.js",` +
		`"vendor/lit":"https://cdn.example.com/assets/vendor/lit.0badf00d.mjs"},` +
		`"integrity":{"https://cdn.example.com/assets/js/app.1a2b3c4d.js":"sha384-APP",` +
		`"https://cdn.example.com/assets/js/controllers/hello.5e6f7a8b.js":"sha384-HELLO"}}</script>` + "\n" +
		`<link rel="modulepreload" href="https://cdn.example.com/assets/js/x.11111111.js?a=1&amp;b=&#34;2&#34;" crossorigin="anonymous">` + "\n" +
		`<link rel="modulepreload" href="https://cdn.example.com/assets/js/app.1a2b3c4d.js" integrity="sha384-APP" crossorigin="anonymous">` + "\n" +
		`<link rel="modulepreload" href="https://cdn.example.com/assets/js/controllers/hello.5e6f7a8b.js" integrity="sha384-HELLO" crossorigin="anonymous">` + "\n" +
		`<link rel="modulepreload" href="https://cdn.example.com/assets/vendor/lit.0badf00d.mjs" crossorigin="anonymous">`
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
	if strings.Count(got, "</script>") != 1 {
		t.Fatalf("a value closed the script element:\n%s", got)
	}

	var b strings.Builder
	tag, err := r.ImportMapTag(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := tag.Render(context.Background(), &b); err != nil || b.String() != want {
		t.Fatalf("Render = %q, %v", b.String(), err)
	}
}

func TestImportMapResolveAndServe(t *testing.T) {
	r := ImportMap(importMapFS())
	a, err := r.Resolve(context.Background(), "app.css")
	if err != nil || a.URL != "/assets/app.5f2c9e1a.css" || a.Integrity != "sha384-CSS" {
		t.Fatalf("Resolve = %+v, %v", a, err)
	}
	if _, err := r.Resolve(context.Background(), "nope.js"); !errors.Is(err, ErrUnknownAsset) {
		t.Fatalf("err = %v, want ErrUnknownAsset", err)
	}
	rec := get(r.Handler(), "/assets/js/app.1a2b3c4d.js", "br")
	if rec.Code != http.StatusOK || rec.Body.String() != "BR" || rec.Header().Get("Content-Encoding") != "br" {
		t.Fatalf("handler: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Encoding"))
	}
	d := r.Describe()
	if d.Provider != "importmap" || d.ManifestEntries != 5 || d.Settings["modules"] != "4" || d.SRI != "sha384" {
		t.Fatalf("Describe = %+v", d)
	}
}

func TestImportMapMissingManifest(t *testing.T) {
	r := ImportMap(fstest.MapFS{})
	if _, err := r.Resolve(context.Background(), "js/app.js"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Resolve err = %v", err)
	}
	if _, err := r.ImportMapHTML(); err == nil {
		t.Fatal("ImportMapHTML: no error")
	}
	if rec := get(r.Handler(), "/assets/js/app.1a2b3c4d.js", ""); rec.Code != http.StatusInternalServerError {
		t.Fatalf("handler status = %d", rec.Code)
	}
	if d := r.Describe(); d.Settings["manifest"] != "unavailable" {
		t.Fatalf("Describe = %+v", d)
	}
}
