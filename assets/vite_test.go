package assets

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

const viteChunks = `{
	"src/main.ts": {"file": "assets/main-AbC1.js", "src": "src/main.ts", "isEntry": true, "css": ["assets/main-DeF2.css"], "imports": ["_shared-GhI3.js", "_lazy-Zz9.js"], "dynamicImports": ["src/page.ts"]},
	"_shared-GhI3.js": {"file": "assets/shared-GhI3.js", "css": ["assets/shared-JkL4.css", "assets/main-DeF2.css"], "imports": ["src/main.ts"]},
	"_lazy-Zz9.js": {"file": "assets/lazy-Zz9.js", "imports": ["_shared-GhI3.js"]},
	"src/page.ts": {"file": "assets/page-MnO5.js", "isDynamicEntry": true},
	"src/theme.css": {"file": "assets/theme-PqR6.css", "src": "src/theme.css", "isEntry": true}
}`

const viteFletchManifest = `{"entries":{
	"src/main.ts":{"url":"/assets/main-AbC1.js","integrity":"sha384-MAIN"},
	"src/theme.css":{"url":"/assets/theme-PqR6.css","integrity":"sha384-THEME"},
	"assets/main-AbC1.js":{"url":"/assets/main-AbC1.js","integrity":"sha384-MAIN"},
	"assets/main-DeF2.css":{"url":"/assets/main-DeF2.css","integrity":"sha384-MAINCSS"},
	"assets/shared-GhI3.js":{"url":"/assets/shared-GhI3.js","integrity":"sha384-SHARED"},
	"assets/shared-JkL4.css":{"url":"/assets/shared-JkL4.css","integrity":"sha384-SHAREDCSS"},
	"assets/lazy-Zz9.js":{"url":"/assets/lazy-Zz9.js","integrity":"sha384-LAZY"},
	"assets/page-MnO5.js":{"url":"/assets/page-MnO5.js","integrity":"sha384-PAGE"},
	"assets/theme-PqR6.css":{"url":"/assets/theme-PqR6.css","integrity":"sha384-THEME"}
}}`

func viteFS() *countingFS {
	return &countingFS{FS: fstest.MapFS{
		ManifestFile:            {Data: []byte(viteFletchManifest)},
		ViteManifestFile:        {Data: []byte(viteChunks)},
		"main-AbC1.js":          {Data: []byte("console.log(1)")},
		"main-AbC1.js.gz":       {Data: []byte("GZ")},
		"vite-manifest.json.gz": {Data: []byte("never served")},
	}}
}

func TestViteProdTags(t *testing.T) {
	fsys := viteFS()
	r := Vite(ViteRoot("web"), ViteManifest(fsys), WithCDN("https://cdn.example.com/"))
	if n := fsys.opens.Load(); n != 0 {
		t.Fatalf("constructor opened %d files", n)
	}
	got, err := r.Tags(context.Background(), "src/main.ts")
	if err != nil {
		t.Fatal(err)
	}
	cdn := "https://cdn.example.com"
	want := strings.Join([]string{
		`<link rel="stylesheet" href="` + cdn + `/assets/main-DeF2.css" integrity="sha384-MAINCSS" crossorigin="anonymous">`,
		`<link rel="stylesheet" href="` + cdn + `/assets/shared-JkL4.css" integrity="sha384-SHAREDCSS" crossorigin="anonymous">`,
		`<link rel="modulepreload" href="` + cdn + `/assets/shared-GhI3.js" integrity="sha384-SHARED" crossorigin="anonymous">`,
		`<link rel="modulepreload" href="` + cdn + `/assets/lazy-Zz9.js" integrity="sha384-LAZY" crossorigin="anonymous">`,
		`<script type="module" src="` + cdn + `/assets/main-AbC1.js" integrity="sha384-MAIN" crossorigin="anonymous"></script>`,
	}, "\n")
	if string(got) != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}

	css, err := Vite(ViteManifest(viteFS())).Tags(context.Background(), "src/theme.css")
	if err != nil || string(css) != `<link rel="stylesheet" href="/assets/theme-PqR6.css" integrity="sha384-THEME">` {
		t.Fatalf("css entry = %q, %v", css, err)
	}
	if _, err := r.Tags(context.Background(), "src/missing.ts"); !errors.Is(err, ErrUnknownAsset) {
		t.Fatalf("err = %v, want ErrUnknownAsset", err)
	}
	if r.ClientTag() != "" {
		t.Fatalf("ClientTag in prod = %q", r.ClientTag())
	}
}

func TestViteProdResolveAndServe(t *testing.T) {
	r := Vite(ViteManifest(viteFS()), WithCDN("https://cdn.example.com"))
	a, err := r.Resolve(context.Background(), "src/main.ts")
	if err != nil || a.URL != "https://cdn.example.com/assets/main-AbC1.js" || a.Integrity != "sha384-MAIN" {
		t.Fatalf("Resolve = %+v, %v", a, err)
	}
	rec := get(r.Handler(), "/assets/main-AbC1.js", "gzip, br")
	if rec.Code != http.StatusOK || rec.Body.String() != "GZ" || rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("handler: %d %q %q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Encoding"))
	}
	if rec := get(r.Handler(), "/assets/vite-manifest.json", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("manifest served: %d", rec.Code)
	}
	d := r.Describe()
	if d.Provider != "vite" || d.Settings["mode"] != "prod" || d.ManifestEntries != 9 || d.SRI != "sha384" || d.CDN != "https://cdn.example.com" {
		t.Fatalf("Describe = %+v", d)
	}
}

func TestViteProdWithoutBuildOutput(t *testing.T) {
	r := Vite(ViteRoot("web"))
	if _, err := r.Resolve(context.Background(), "src/main.ts"); err == nil || !strings.Contains(err.Error(), "ViteManifest") {
		t.Fatalf("err = %v", err)
	}
	if d := r.Describe(); d.Settings["manifest"] != "unavailable" || d.Settings["root"] != "web" {
		t.Fatalf("Describe = %+v", d)
	}
}

func TestViteDev(t *testing.T) {
	var gotPath, gotHost string
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotHost = r.URL.Path, r.Host
		_, _ = w.Write([]byte("from vite"))
	}))
	defer dev.Close()

	r := Vite(ViteDevServer(dev.URL+"/"), ViteManifest(fstest.MapFS{}), WithCDN("https://cdn.example.com"))
	a, err := r.Resolve(context.Background(), "src/a b.ts")
	if err != nil || a.URL != dev.URL+"/src/a%20b.ts" {
		t.Fatalf("Resolve = %+v, %v", a, err)
	}
	if _, err := r.Resolve(context.Background(), "../etc/passwd"); !errors.Is(err, ErrUnknownAsset) {
		t.Fatalf("err = %v, want ErrUnknownAsset", err)
	}
	tags, err := r.Tags(context.Background(), "src/main.ts")
	want := `<script type="module" src="` + dev.URL + `/@vite/client"></script>` + "\n" +
		`<script type="module" src="` + dev.URL + `/src/main.ts"></script>`
	if err != nil || string(tags) != want {
		t.Fatalf("Tags = %q, %v", tags, err)
	}

	req := httptest.NewRequest("GET", "http://app.test/assets/logo.svg", nil)
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, req)
	if rec.Body.String() != "from vite" || gotPath != "/assets/logo.svg" || gotHost != strings.TrimPrefix(dev.URL, "http://") {
		t.Fatalf("proxy: body %q path %q host %q", rec.Body.String(), gotPath, gotHost)
	}
}

func TestViteDescribeRedactsDevServer(t *testing.T) {
	d := Vite(ViteDevServer("http://user:secret@localhost:5173/?token=abc")).Describe()
	if d.Settings["mode"] != "dev" || d.Settings["dev_server"] != "http://localhost:5173/" {
		t.Fatalf("Describe = %+v", d)
	}
	if rec := get(Vite(ViteDevServer("localhost:5173")).Handler(), "/assets/x.js", ""); rec.Code != http.StatusBadGateway {
		t.Fatalf("invalid dev server status = %d", rec.Code)
	}
}
