package main

import (
	"bytes"
	"context"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

var updateIslands = flag.Bool("update-islands", false, "rewrite generated island codecs")

const quickPkg = "github.com/fletchhq/fletch/examples/taskflow/app/quick"

func TestQuickParseCodecIsUpToDate(t *testing.T) {
	src, err := genCodec("../../examples/taskflow/app/quick", quickPkg, "wire", []string{"Task"})
	if err != nil {
		t.Fatal(err)
	}
	path := "../../examples/taskflow/islands/quickparse/wire/codec_gen.go"
	if *updateIslands {
		if err := os.WriteFile(path, src, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(path)
	if !bytes.Equal(got, src) {
		t.Fatal("codec_gen.go is stale: run go test ./cmd/fletch -run TestQuickParseCodecIsUpToDate -update-islands")
	}
}

func TestGenCodecRejectsUnsupportedFields(t *testing.T) {
	dir := t.TempDir()
	writeIslandFile(t, dir, "m.go", "package m\n\ntype A struct{ N int }\ntype B struct{ x string }\ntype C struct{ m map[string]string }\n")
	for _, name := range []string{"A", "B", "C", "Missing"} {
		if _, err := genCodec(dir, "example.com/m", "main", []string{name}); err == nil {
			t.Errorf("%s generated", name)
		}
	}
}

func writeIslandFile(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// islandModule is a module with an island that imports shared/, plus the
// files each case adds.
func islandModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	writeIslandFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.27\n")
	for name, content := range files {
		writeIslandFile(t, dir, name, content)
	}
	return dir
}

func w0501(t *testing.T, dir string) []ax.Diagnostic {
	t.Helper()
	diags, err := checkIslands(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	return diags
}

func TestW0501ForbiddenImports(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		file  string
		line  int
		want  string
	}{
		{"fmt in the island", map[string]string{
			"islands/a/main.go": "package main\n\nimport \"fmt\"\n\nfunc main() { fmt.Println() }\n",
		}, "islands/a/main.go", 3, "imports fmt"},
		{"json in a shared package", map[string]string{
			"islands/a/main.go": "package main\n\nimport \"example.com/app/shared\"\n\nfunc main() { shared.F() }\n",
			"shared/shared.go":  "package shared\n\nimport (\n\t\"strings\"\n\t\"encoding/json\"\n)\n\nfunc F() { json.Valid(nil); strings.ToLower(\"\") }\n",
		}, "shared/shared.go", 5, "imports encoding/json"},
		{"reflect two packages down", map[string]string{
			"islands/a/main.go": "package main\n\nimport \"example.com/app/one\"\n\nfunc main() { one.F() }\n",
			"one/one.go":        "package one\n\nimport \"example.com/app/two\"\n\nfunc F() { two.F() }\n",
			"two/two.go":        "package two\n\nimport \"reflect\"\n\nfunc F() { reflect.TypeOf(1) }\n",
		}, "two/two.go", 3, "imports reflect"},
		{"regexp", map[string]string{
			"islands/a/main.go": "package main\n\nimport \"regexp\"\n\nfunc main() { regexp.MustCompile(\"a\") }\n",
		}, "islands/a/main.go", 3, "imports regexp"},
		{"a std package that pulls in fmt", map[string]string{
			"islands/a/main.go": "package main\n\nimport \"log\"\n\nfunc main() { log.Println() }\n",
		}, "islands/a/main.go", 3, "imports log, which pulls in fmt"},
		{"wasm_unknown tagged file", map[string]string{
			"islands/a/main.go": "package main\n\nfunc main() {}\n",
			"islands/a/u.go":    "//go:build wasm_unknown\n\npackage main\n\nimport \"fmt\"\n\nfunc init() { fmt.Println() }\n",
		}, "islands/a/u.go", 5, "imports fmt"},
		{"wasm tagged file", map[string]string{
			"islands/a/main.go": "package main\n\nfunc main() {}\n",
			"islands/a/w.go":    "//go:build wasm\n\npackage main\n\nimport \"fmt\"\n\nfunc init() { fmt.Println() }\n",
		}, "islands/a/w.go", 5, "imports fmt"},
		{"wasm_unknown and not wasm tagged file", map[string]string{
			"islands/a/main.go": "package main\n\nfunc main() {}\n",
			"islands/a/u.go":    "//go:build wasm_unknown && !wasm\n\npackage main\n\nimport \"fmt\"\n\nfunc init() { fmt.Println() }\n",
		}, "islands/a/u.go", 5, "imports fmt"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			diags := w0501(t, islandModule(t, c.files))
			if len(diags) != 1 {
				t.Fatalf("diagnostics = %+v", diags)
			}
			d := diags[0]
			if d.Code != "W0501" || d.Severity != ax.SeverityError || d.File != c.file || d.Line != c.line || !strings.Contains(d.Message, c.want) {
				t.Fatalf("got %+v, want %s:%d %q", d, c.file, c.line, c.want)
			}
		})
	}
}

func TestW0501CleanIslandAndNoIslands(t *testing.T) {
	clean := islandModule(t, map[string]string{
		"islands/a/main.go": "package main\n\nimport (\n\t\"slices\"\n\t\"strings\"\n\t\"time\"\n)\n\nfunc main() { _ = slices.Max([]int{1}); _ = strings.ToLower(\"\"); _ = time.Now() }\n",
	})
	if diags := w0501(t, clean); len(diags) != 0 {
		t.Fatalf("clean island: %+v", diags)
	}
	if diags := w0501(t, islandModule(t, nil)); len(diags) != 0 {
		t.Fatalf("no islands: %+v", diags)
	}
}

func TestW0501IgnoresTests(t *testing.T) {
	dir := islandModule(t, map[string]string{
		"islands/a/main.go":      "package main\n\nfunc main() {}\n",
		"islands/a/main_test.go": "package main\n\nimport \"fmt\"\n\nfunc init() { fmt.Println() }\n",
	})
	if diags := w0501(t, dir); len(diags) != 0 {
		t.Fatalf("%+v", diags)
	}
}

func TestQuickParseIslandPassesW0501(t *testing.T) {
	diags, err := checkIslands(context.Background(), "../../examples/taskflow")
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 0 {
		t.Fatalf("quickparse: %+v", diags)
	}
}

func TestIslandBudget(t *testing.T) {
	for _, c := range []struct {
		n    int
		code string
	}{
		{1, ""}, {islandBudgetTarget, ""}, {islandBudgetWarn, ""},
		{islandBudgetWarn + 1, "W0502"}, {islandBudgetFail, "W0502"}, {islandBudgetFail + 1, "W0503"},
	} {
		diags := checkIslandBudget("a", c.n)
		switch {
		case c.code == "" && len(diags) != 0, c.code != "" && (len(diags) != 1 || diags[0].Code != c.code):
			t.Errorf("%d bytes: %+v, want %q", c.n, diags, c.code)
		}
	}
	if d := checkIslandBudget("a", islandBudgetFail+1); d[0].Severity != ax.SeverityError {
		t.Error("W0503 is not an error")
	}
	if d := checkIslandBudget("a", islandBudgetWarn+1); d[0].Severity != ax.SeverityWarning {
		t.Error("W0502 is not a warning")
	}
}

func TestTinyGoArgs(t *testing.T) {
	b := islandBuild{Root: "/repo/examples/taskflow", Name: "quickparse", Out: "/out/quickparse.wasm", Prod: true, GC: "leaking", Cache: "vol"}
	got := b.tinygoArgs("./islands/quickparse", "/out/quickparse.wasm")
	want := "build -o /out/quickparse.wasm -target=wasm-unknown -no-debug -opt=z -panic=trap -gc=leaking ./islands/quickparse"
	if strings.Join(got, " ") != want {
		t.Fatalf("prod args = %v", got)
	}
	b.Prod, b.GC = false, ""
	dev := b.tinygoArgs("p", "o")
	if !slices.Contains(dev, "-opt=1") || !slices.Contains(dev, "-gc=conservative") {
		t.Fatalf("dev build args = %v", dev)
	}
	docker := strings.Join(islandBuild{Root: "/repo/examples/taskflow", Name: "q", Out: "/o/q.wasm", Prod: true}.dockerArgs("/repo", "/o"), " ")
	for _, want := range []string{"-v /repo:/src", "-v /o:/out", "-w /src/examples/taskflow", pinnedTinyGoImage + " tinygo build -o /out/q.wasm"} {
		if !strings.Contains(docker, want) {
			t.Errorf("docker args miss %q: %s", want, docker)
		}
	}
	if !strings.Contains(pinnedTinyGoImage, "@sha256:") || !strings.Contains(pinnedTinyGoImage, pinnedTinyGoVersion) {
		t.Fatal("the image is not pinned by version and digest")
	}
}

func fakeTinyGo(t *testing.T, version string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "tinygo")
	script := "#!/bin/sh\necho 'tinygo version " + version + " darwin/arm64 (using go version go1.27.4 and LLVM version 22.1.4)'\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func TestResolveRunner(t *testing.T) {
	ctx := context.Background()
	t.Setenv("FLETCH_TINYGO_SHA256", "")

	t.Setenv("FLETCH_TINYGO", fakeTinyGo(t, pinnedTinyGoVersion))
	if r, err := resolveRunner(ctx); err != nil || r.docker || r.bin != os.Getenv("FLETCH_TINYGO") {
		t.Fatalf("pinned binary: %+v, %v", r, err)
	}

	t.Setenv("FLETCH_TINYGO", fakeTinyGo(t, "0.1.0"))
	if _, err := resolveRunner(ctx); err == nil || !strings.Contains(err.Error(), "pins TinyGo") {
		t.Fatalf("other version: %v", err)
	}

	t.Setenv("FLETCH_TINYGO", fakeTinyGo(t, pinnedTinyGoVersion))
	t.Setenv("FLETCH_TINYGO_SHA256", strings.Repeat("0", 64))
	if _, err := resolveRunner(ctx); err == nil || !strings.Contains(err.Error(), "SHA256") {
		t.Fatalf("wrong checksum: %v", err)
	}

	t.Setenv("FLETCH_TINYGO", "")
	t.Setenv("FLETCH_TINYGO_SHA256", "")
	empty := t.TempDir()
	t.Setenv("PATH", empty)
	if _, err := resolveRunner(ctx); err == nil {
		t.Fatal("no TinyGo and no Docker resolved")
	}
	docker := filepath.Join(empty, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if r, err := resolveRunner(ctx); err != nil || !r.docker {
		t.Fatalf("docker fallback: %+v, %v", r, err)
	}
}

// TestBuildQuickParse compiles the island for real. It needs TinyGo or
// Docker, so it runs only when FLETCH_TEST_TINYGO is set.
func TestBuildQuickParse(t *testing.T) {
	if os.Getenv("FLETCH_TEST_TINYGO") == "" {
		t.Skip("set FLETCH_TEST_TINYGO=1 to build the island with TinyGo")
	}
	if _, err := exec.LookPath("docker"); err != nil && os.Getenv("FLETCH_TINYGO") == "" {
		t.Skip("no docker and no FLETCH_TINYGO")
	}
	var log bytes.Buffer
	out := filepath.Join(t.TempDir(), "quickparse.wasm")
	res, err := buildIsland(context.Background(), islandBuild{
		Root: "../../examples/taskflow", Name: "quickparse", Out: out, Prod: true,
	}, &log)
	if err != nil {
		t.Fatalf("%v\n%s", err, log.String())
	}
	t.Logf("raw %d, brotli %d, %s, %s", res.Raw, res.Brotli, res.Duration, res.Runner)
	if res.Brotli > islandBudgetTarget {
		t.Fatalf("over the %d-byte target: %+v", islandBudgetTarget, res.Diags)
	}
	// The built module runs in the real host glue.
	if node, err := exec.LookPath("node"); err == nil {
		cmd := exec.Command("go", "test", "-count=1", "-run", "TestRuntimeIslandBridge", "./client")
		cmd.Dir = "../../live"
		cmd.Env = append(os.Environ(), "GOWORK=off", "FLETCH_TEST_NODE_RUNTIME=1", "FLETCH_TEST_ISLAND_WASM="+out, "PATH="+filepath.Dir(node)+string(os.PathListSeparator)+os.Getenv("PATH"))
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("host glue: %v\n%s", err, b)
		}
	}
}

func TestCheckReportsW0501WithRelativePaths(t *testing.T) {
	dir := islandModule(t, map[string]string{
		"islands/a/main.go": "package main\n\nimport \"regexp\"\n\nfunc main() { regexp.MustCompile(\"a\") }\n",
	})
	t.Chdir(dir)
	diags, err := runCheck(context.Background(), os.Stderr, checkOptions{noGo: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 || diags[0].Code != "W0501" || diags[0].File != "islands/a/main.go" || diags[0].Line != 3 {
		t.Fatalf("diagnostics = %+v", diags)
	}
}

func TestRunIslandDispatch(t *testing.T) {
	var out, errBuf bytes.Buffer
	if code := run([]string{"island"}, &out, &errBuf); code != 2 {
		t.Fatalf("run([island]) exit = %d, want 2 (stderr: %s)", code, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "usage: fletch island") {
		t.Fatalf("stderr = %q, want island usage", errBuf.String())
	}

	out.Reset()
	errBuf.Reset()
	tmp := t.TempDir()
	outFile := filepath.Join(tmp, "codec_gen.go")
	writeIslandFile(t, tmp, "doc.go", "package wire\n")
	if code := run([]string{"island", "gen", "../../examples/taskflow/app/quick", quickPkg, outFile, "Task"}, &out, &errBuf); code != 0 {
		t.Fatalf("run([island gen]) exit = %d, stderr: %s", code, errBuf.String())
	}
	if b, err := os.ReadFile(outFile); err != nil || !bytes.Contains(b, []byte("var TaskCodec")) {
		t.Fatalf("generated codec missing TaskCodec: err=%v", err)
	}
}
