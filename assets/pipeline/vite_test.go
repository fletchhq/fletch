package pipeline_test

import (
	"context"
	"crypto/sha512"
	"encoding/base64"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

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
	if mode == "dev" || mode == "dev-fail" {
		return fakeViteDev(mode, args)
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
		_, _ = w.Write([]byte("vite"))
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

// fakeViteDev serves as the Vite dev server on --port until interrupted.
func fakeViteDev(mode string, args []string) error {
	logf := func(s string) {
		f, _ := os.OpenFile(os.Getenv("FLETCH_FAKE_VITE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fmt.Fprintln(f, s)
		f.Close()
	}
	logf("args " + strings.Join(args, " "))
	if mode == "dev-fail" {
		return fmt.Errorf("error when starting dev server: port is already in use")
	}
	i := slices.Index(args, "--port")
	if i < 0 || i+1 >= len(args) {
		return fmt.Errorf("no --port in %q", args)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+args[i+1])
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "fake vite dev pid=%d path=%s", os.Getpid(), r.URL.Path)
	})}
	go func() {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt)
		<-sig
		srv.Close()
	}()
	if err := srv.Serve(ln); err != http.ErrServerClosed {
		return err
	}
	logf("stopped")
	return nil
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return fmt.Sprint(ln.Addr().(*net.TCPAddr).Port)
}

func fakeViteDevPipeline(t *testing.T, mode string) (*pipeline.VitePipeline, string) {
	t.Helper()
	t.Setenv("FLETCH_FAKE_VITE", mode)
	t.Setenv("FLETCH_FAKE_VITE_LOG", filepath.Join(t.TempDir(), "fake-vite.log"))
	addr := "127.0.0.1:" + freePort(t)
	return pipeline.NewVite(t.TempDir(),
		pipeline.ViteDevServer("http://"+addr),
		pipeline.ViteDevCommand(os.Args[0], "-test.run=^TestFakeVite$", "--"),
	), addr
}

func TestViteStartRunsAndStopsTheDevServer(t *testing.T) {
	p, addr := fakeViteDevPipeline(t, "dev")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	rec := httptest.NewRecorder()
	p.DevHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/assets/src/main.ts", nil))
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.HasPrefix(body, "fake vite dev pid=") || !strings.HasSuffix(body, "path=/assets/src/main.ts") {
		t.Fatalf("proxy: %d %q", rec.Code, body)
	}
	if strings.Contains(body, fmt.Sprintf("pid=%d ", os.Getpid())) {
		t.Fatalf("response came from the test process, not the dev server: %q", body)
	}
	_, port, _ := net.SplitHostPort(addr)
	log, _ := os.ReadFile(os.Getenv("FLETCH_FAKE_VITE_LOG"))
	if !strings.Contains(string(log), "--port "+port+" --strictPort") {
		t.Fatalf("dev server args: %q", log)
	}

	cancel()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("dev server still listening after cancel")
	}
	if runtime.GOOS != "windows" {
		if log, _ := os.ReadFile(os.Getenv("FLETCH_FAKE_VITE_LOG")); !strings.Contains(string(log), "stopped") {
			t.Fatalf("dev server did not shut down on interrupt: %q", log)
		}
	}
}

func TestViteStartReportsEarlyExit(t *testing.T) {
	p, _ := fakeViteDevPipeline(t, "dev-fail")
	err := p.Start(context.Background())
	if err == nil || !strings.Contains(err.Error(), "port is already in use") {
		t.Fatalf("err = %v, want the dev server's output", err)
	}
}

func TestViteStartUsesARunningDevServer(t *testing.T) {
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("already running"))
	}))
	defer dev.Close()
	p := pipeline.NewVite(t.TempDir(), pipeline.ViteDevServer(dev.URL), pipeline.ViteDevCommand("fletch-no-such-vite"))
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	rec := httptest.NewRecorder()
	p.DevHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/assets/x.js", nil))
	if rec.Body.String() != "already running" {
		t.Fatalf("proxy: %q", rec.Body.String())
	}
}

func TestViteCloseStopsWrappedChild(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix process group test")
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "wrap.sh")
	script := "#!/bin/sh\ntrap 'exit 0' INT\n\"$FLETCH_TEST_BIN\" -test.run=^TestFakeVite$ -- \"$@\" </dev/null >/dev/null 2>&1 &\nwait\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLETCH_TEST_BIN", os.Args[0])
	t.Setenv("FLETCH_FAKE_VITE", "dev")
	t.Setenv("FLETCH_FAKE_VITE_LOG", filepath.Join(dir, "fake-vite.log"))

	addr := "127.0.0.1:" + freePort(t)
	p := pipeline.NewVite(dir,
		pipeline.ViteDevServer("http://"+addr),
		pipeline.ViteDevCommand("/bin/sh", wrapper),
	)
	if err := p.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	p.DevHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/assets/src/main.ts", nil))
	if rec.Code != http.StatusOK {
		_ = p.Close()
		t.Fatalf("proxy before close: %d %q", rec.Code, rec.Body.String())
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("wrapped child dev server still listening after Close")
	}
}
