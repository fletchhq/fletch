package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/assets"
)

func TestNewJSFlagRefusals(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--js", "webpack"}, `--js "webpack": use one of esbuild, importmap, vite`},
		{[]string{"--pm", "bun"}, "--pm applies only to --js vite"},
		{[]string{"--js", "importmap", "--pm", "pnpm"}, "--pm applies only to --js vite"},
		{[]string{"--js", "vite", "--pm", "yarn"}, `--pm "yarn": use one of npm, pnpm, bun`},
	} {
		_, errOut, code := runCLI(t, append([]string{"new", "x"}, tc.args...)...)
		if code != 2 || !strings.Contains(errOut, tc.want) {
			t.Errorf("new x %v: exit %d %q, want 2 and %q", tc.args, code, errOut, tc.want)
		}
		if _, err := os.Stat("x"); err == nil {
			t.Fatalf("new x %v wrote files", tc.args)
		}
	}
}

// TestNewJSEsbuildIsTheDefault: --js esbuild writes exactly the files of
// fletch new without --js, and records no front end in the manifest.
func TestNewJSEsbuildIsTheDefault(t *testing.T) {
	plain, err := scaffoldFiles("demo", "example.com/demo", "")
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := scaffoldFilesWith("demo", "example.com/demo", "", scaffoldVariant{js: "esbuild"})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != len(explicit) {
		t.Fatalf("--js esbuild writes %d files, the default %d", len(explicit), len(plain))
	}
	for i := range plain {
		if plain[i] != explicit[i] {
			t.Fatalf("--js esbuild differs from the default at %s", plain[i].path)
		}
	}
	dir := filepath.Join(t.TempDir(), "demo")
	if _, errOut, code := runCLI(t, "new", "demo", "--dir", dir, "--js", "esbuild"); code != 0 {
		t.Fatal(errOut)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, filepath.FromSlash(scaffoldManifestPath)))
	if strings.Contains(string(raw), `"js"`) || strings.Contains(string(raw), "package_manager") {
		t.Fatalf("the default manifest names a front end:\n%s", raw)
	}
	for _, f := range []string{"web", "resources/app/main.js"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			t.Errorf("the default scaffold has %s", f)
		}
	}
}

// newJSApp scaffolds an app against the local checkout, checks that it
// builds, vets, and passes its tests, and enters it.
func newJSApp(t *testing.T, name string, flags ...string) string {
	t.Helper()
	root := scaffoldRoot(t)
	dir := filepath.Join(t.TempDir(), name)
	args := append([]string{"new", name, "--dir", dir, "--module", "example.com/" + name, "--fletch-path", root}, flags...)
	out, errOut, code := runCLI(t, args...)
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	goIn(t, dir, "build", "./...")
	goIn(t, dir, "vet", "./...")
	test := goIn(t, dir, "test", "-count=1", "./...")
	for _, want := range []string{"ok  \texample.com/" + name + "/modules/home", "ok  \texample.com/" + name + "/tests"} {
		if !strings.Contains(test, want) {
			t.Fatalf("scaffold tests did not run (%q):\n%s", want, test)
		}
	}
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=readonly")
	return out
}

// requireGenAndCheckClean: fletch gen rewrites no generated file, and
// fletch check reports nothing.
func requireGenAndCheckClean(t *testing.T) {
	t.Helper()
	genned := map[string]string{}
	if err := filepath.WalkDir(".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, "_crest.go") {
			b, _ := os.ReadFile(p)
			genned[p] = string(b)
		}
		return nil
	}); err != nil {
		t.Fatalf("filepath.WalkDir: %v", err)
	}
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	for f, before := range genned {
		if after, _ := os.ReadFile(f); string(after) != before {
			t.Errorf("the scaffolded %s is not what fletch gen writes:\n%s", f, after)
		}
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("fletch check: exit %d %s %s", code, out, errOut)
	}
}

func requireFiles(t *testing.T, present, absent []string) {
	t.Helper()
	for _, f := range present {
		if _, err := os.Stat(filepath.FromSlash(f)); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	for _, f := range absent {
		if _, err := os.Stat(filepath.FromSlash(f)); err == nil {
			t.Errorf("the scaffold must not have %s", f)
		}
	}
}

func TestNewViteScaffold(t *testing.T) {
	for _, pm := range []string{"npm", "pnpm", "bun"} {
		t.Run(pm, func(t *testing.T) {
			name := "v" + pm
			out := newJSApp(t, name, "--js", "vite", "--pm", pm)
			if want := "front end: cd "; !strings.Contains(out, want) || !strings.Contains(out, "/web && "+pm+" install") {
				t.Errorf("fletch new does not say how to install the front end:\n%s", out)
			}
			requireFiles(t,
				[]string{"web/package.json", "web/vite.config.ts", "web/tsconfig.json", "web/src/main.ts", "web/src/style.css", "bootstrap/assets.go", "ui/layouts/app.crest", "ui/layouts/app_crest.go"},
				[]string{"resources", "web/node_modules", "package.json"})
			if a := readText(t, "bootstrap/assets.go"); !strings.Contains(a, `assets.ViteRoot("web"), assets.ViteRuntime("`+pm+`")`) {
				t.Errorf("bootstrap/assets.go does not wire Vite with %s:\n%s", pm, a)
			}
			if l := readText(t, "ui/layouts/app.crest"); !strings.Contains(l, `<assets.ViteTags entry="src/main.ts" />`) || strings.Contains(l, "asset(") {
				t.Errorf("layout:\n%s", l)
			}
			if pj := readText(t, "web/package.json"); !strings.Contains(pj, `"name": "`+name+`-web"`) || !strings.Contains(pj, `"vite"`) {
				t.Errorf("web/package.json:\n%s", pj)
			}
			if gi := readText(t, ".gitignore"); !strings.Contains(gi, "\nweb/node_modules/\nweb/dist/\n") || !strings.Contains(gi, "public/dist/\n") {
				t.Errorf(".gitignore:\n%s", gi)
			}
			m, err := readScaffoldManifest(".")
			if err != nil || m.JS != "vite" || m.PackageManager != pm {
				t.Fatalf("manifest js=%q pm=%q %v", m.JS, m.PackageManager, err)
			}
			if _, ok := m.Files["resources/js/app.js"]; ok {
				t.Error("the manifest tracks resources/js/app.js of a Vite app")
			}
			if _, ok := m.Files["web/vite.config.ts"]; !ok {
				t.Error("the manifest does not track web/vite.config.ts")
			}
			requireGenAndCheckClean(t)

			out, errOut, code := runCLI(t, "ax", "inspect", "--json")
			if code != 0 || !strings.Contains(out, `"runtime": "`+pm+`"`) || !strings.Contains(out, `"root": "web"`) {
				t.Fatalf("ax inspect does not report the Vite root and runtime: exit %d %s\n%s", code, errOut, out)
			}
			rep := runUpgradeJSON(t, "--dry-run --no-tidy --skip-gen --skip-ax --skip-check", 0)
			if len(rep.Updated)+len(rep.Added)+len(rep.Merged)+len(rep.Conflicts)+len(rep.NeedsReview) != 0 {
				t.Fatalf("upgrade of a fresh Vite app plans changes: %+v", rep)
			}
		})
	}
}

func TestNewImportMapScaffold(t *testing.T) {
	newJSApp(t, "imap", "--js", "importmap")
	requireFiles(t,
		[]string{"resources/css/app.css", "resources/app/main.js", "resources/app/greet.js", "bootstrap/assets.go"},
		[]string{"resources/js", "web"})
	if a := readText(t, "bootstrap/assets.go"); !strings.Contains(a, "assets.ImportMap(dist)") {
		t.Errorf("bootstrap/assets.go:\n%s", a)
	}
	if l := readText(t, "ui/layouts/app.crest"); !strings.Contains(l, `<assets.ImportMapTags entry="app/main" />`) {
		t.Errorf("layout:\n%s", l)
	}
	m, err := readScaffoldManifest(".")
	if err != nil || m.JS != "importmap" || m.PackageManager != "" {
		t.Fatalf("manifest js=%q pm=%q %v", m.JS, m.PackageManager, err)
	}
	requireGenAndCheckClean(t)

	out, errOut, code := runCLI(t, "assets", "build", "--json")
	if code != 0 {
		t.Fatalf("assets build: exit %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(".fletch", "bin", "app")); err == nil {
		t.Error("assets build compiled an app that has no vite.config")
	}
	r := assets.ImportMap(os.DirFS(filepath.Join("public", "dist")))
	html, err := r.ImportMapHTML()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"app/main":"/assets/app/main.`, `"app/greet":"/assets/app/greet.`} {
		if !strings.Contains(html, want) {
			t.Errorf("import map lacks %s:\n%s", want, html)
		}
	}
	main, err := r.Resolve(t.Context(), "app/main.js")
	if err != nil {
		t.Fatal(err)
	}
	built, _ := os.ReadFile(filepath.Join("public", "dist", filepath.FromSlash(strings.TrimPrefix(main.URL, "/assets/"))))
	if !strings.Contains(string(built), `from "app/greet"`) {
		t.Errorf("app/main was bundled instead of importing app/greet through the map:\n%s", built)
	}
	rep := runUpgradeJSON(t, "--dry-run --no-tidy --skip-gen --skip-ax --skip-check", 0)
	if len(rep.Updated)+len(rep.Added)+len(rep.Merged)+len(rep.Conflicts)+len(rep.NeedsReview) != 0 {
		t.Fatalf("upgrade of a fresh import map app plans changes: %+v", rep)
	}

	writeFiles(t, map[string]string{"bootstrap/devsource_test.go": importMapDevSourceTest})
	if out := goIn(t, ".", "test", "-count=1", "-run", "TestImportMapDevServesSources", "./bootstrap"); !strings.Contains(out, "ok  \texample.com/imap/bootstrap") {
		t.Fatalf("the dev resolver test did not run:\n%s", out)
	}
}

// importMapDevSourceTest runs inside the scaffolded import map app, after
// fletch assets build wrote public/dist: in dev mode the resolver serves
// resources/app/main.js as it is now, not the build.
const importMapDevSourceTest = `package bootstrap

import (
	"context"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestImportMapDevServesSources(t *testing.T) {
	t.Chdir("..")
	if _, err := os.Stat("public/dist/manifest.json"); err != nil {
		t.Fatal("no production build to shadow the sources")
	}
	prod, err := assetResolver().Resolve(context.Background(), "app/main.js")
	if err != nil || prod.URL == "/assets/app/main.js" {
		t.Fatalf("outside dev mode the resolver does not serve the build: %+v %v", prod, err)
	}

	t.Setenv("FLETCH_DEV", "1")
	orig, err := os.ReadFile("resources/app/main.js")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.WriteFile("resources/app/main.js", orig, 0o644) })
	r := assetResolver()
	a, err := r.Resolve(context.Background(), "app/main.js")
	if err != nil || a.URL != "/assets/app/main.js" {
		t.Fatalf("dev Resolve = %+v %v, want the source", a, err)
	}
	const edited = "console.log(\"edited in dev\")\n"
	if err := os.WriteFile("resources/app/main.js", []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", a.URL, nil))
	body, _ := io.ReadAll(rec.Body)
	if rec.Code != 200 || !strings.Contains(string(body), "edited in dev") {
		t.Fatalf("GET %s = %d %q, want the edited source", a.URL, rec.Code, body)
	}
}
`

const fakeViteBuildScript = `#!/bin/sh
printf '%s\n' "$(basename "$0") $*" >> "$FLETCH_FAKE_RUNTIME_LOG"
out=""
while [ $# -gt 0 ]; do
  if [ "$1" = "--outDir" ]; then out="$2"; fi
  shift
done
mkdir -p "$out/assets" "$out/.vite"
printf 'console.log(1)\n' > "$out/assets/main-AbC1.js"
printf 'body{color:red}\n' > "$out/assets/main-DeF2.css"
printf '{"src/main.ts":{"file":"assets/main-AbC1.js","src":"src/main.ts","isEntry":true,"css":["assets/main-DeF2.css"]}}' > "$out/.vite/manifest.json"
`

// TestBuildRunsTheAppsVite: for a Vite app, fletch assets build and fletch
// build run vite build with the runtime the app names, through a fake
// pnpm, and the app's resolver serves the result.
func TestBuildRunsTheAppsVite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the fake pnpm is a shell script")
	}
	newJSApp(t, "vbuild", "--js", "vite", "--pm", "pnpm")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "pnpm"), []byte(fakeViteBuildScript), 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(t.TempDir(), "runtime.log")
	t.Setenv("FLETCH_FAKE_RUNTIME_LOG", logFile)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	out, errOut, code := runCLI(t, "assets", "build")
	if code != 0 || !strings.Contains(out, "from web (vite) into public/dist") {
		t.Fatalf("assets build: exit %d %s %s", code, out, errOut)
	}
	if log, _ := os.ReadFile(logFile); !strings.HasPrefix(string(log), "pnpm exec vite build --outDir ") {
		t.Fatalf("assets build ran %q, want pnpm exec vite build", log)
	}
	for _, f := range []string{"main-AbC1.js", "main-DeF2.css", assets.ManifestFile, assets.ViteManifestFile} {
		if _, err := os.Stat(filepath.Join("public", "dist", f)); err != nil {
			t.Errorf("public/dist lacks %s", f)
		}
	}
	tags, err := assets.Vite(assets.ViteManifest(os.DirFS(filepath.Join("public", "dist")))).Tags(t.Context(), "src/main.ts")
	if err != nil || !strings.Contains(string(tags), `href="/assets/main-DeF2.css"`) || !strings.Contains(string(tags), `src="/assets/main-AbC1.js"`) {
		t.Fatalf("Tags of the build = %q %v", tags, err)
	}

	os.Remove(logFile)
	os.RemoveAll(filepath.Join("public", "dist"))
	out, errOut, code = runCLI(t, "build", "--json")
	var res buildResult
	if code != 0 || json.Unmarshal([]byte(out), &res) != nil || !res.Assets {
		t.Fatalf("build: exit %d %s %s", code, out, errOut)
	}
	if log, _ := os.ReadFile(logFile); !strings.HasPrefix(string(log), "pnpm exec vite build --outDir ") {
		t.Fatalf("build ran %q, want pnpm exec vite build", log)
	}
	if _, err := os.Stat(filepath.Join("public", "dist", assets.ViteManifestFile)); err != nil {
		t.Fatal("fletch build did not write the Vite build to public/dist")
	}

	os.Remove(logFile)
	if out, errOut, code := runCLI(t, "build", "--json", "--skip-assets"); code != 0 {
		t.Fatalf("build --skip-assets: exit %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(logFile); err == nil {
		t.Fatal("build --skip-assets ran vite")
	}
}

// TestBuildReportsAMissingViteRuntime: a Vite app whose runtime is not
// installed fails the build with the fix named.
func TestBuildReportsAMissingViteRuntime(t *testing.T) {
	newJSApp(t, "vmissing", "--js", "vite", "--pm", "bun")
	goBin := filepath.Dir(goExe(t))
	t.Setenv("PATH", goBin)
	_, errOut, code := runCLI(t, "assets", "build")
	if code != 1 || !strings.Contains(errOut, "runtime bun needs bun on PATH") {
		t.Fatalf("assets build without bun: exit %d %s", code, errOut)
	}
}

func goExe(t *testing.T) string {
	t.Helper()
	p := filepath.Join(runtime.GOROOT(), "bin", "go") //nolint:staticcheck // SA1019: the test wants the toolchain that built it.
	if runtime.GOOS == "windows" {
		p += ".exe"
	}
	if _, err := os.Stat(p); err != nil {
		t.Skip("no go binary under GOROOT")
	}
	return p
}
