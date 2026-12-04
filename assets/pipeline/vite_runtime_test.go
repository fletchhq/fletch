//go:build unix

package pipeline_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/assets/pipeline"
)

func TestDetectViteRuntime(t *testing.T) {
	for _, tc := range []struct {
		files []string
		want  string
	}{
		{nil, ""},
		{[]string{"bun.lock"}, "bun"},
		{[]string{"bun.lockb"}, "bun"},
		{[]string{"pnpm-lock.yaml"}, "pnpm"},
		{[]string{"package-lock.json"}, "npm"},
		{[]string{"package-lock.json", "pnpm-lock.yaml"}, "pnpm"},
		{[]string{"package-lock.json", "pnpm-lock.yaml", "bun.lockb"}, "bun"},
		{[]string{"yarn.lock"}, ""},
	} {
		root := t.TempDir()
		for _, f := range tc.files {
			writeFile(t, filepath.Join(root, f), "")
		}
		if got := pipeline.DetectViteRuntime(root); got != tc.want {
			t.Errorf("DetectViteRuntime with %v = %q, want %q", tc.files, got, tc.want)
		}
	}
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "bun.lock"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := pipeline.DetectViteRuntime(root); got != "" {
		t.Errorf("a bun.lock directory counted as a lockfile: %q", got)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// fakeRuntimes puts bun, pnpm, and npx shims on a PATH of their own. Each
// logs its name and arguments, then runs the test binary as fake Vite.
func fakeRuntimes(t *testing.T, mode string, names ...string) (logFile string) {
	t.Helper()
	bin := t.TempDir()
	logFile = filepath.Join(t.TempDir(), "runtime.log")
	for _, name := range names {
		writeFile(t, filepath.Join(bin, name), fakeShim(name))
	}
	t.Setenv("PATH", bin)
	t.Setenv("FLETCH_FAKE_RUNTIME_LOG", logFile)
	t.Setenv("FLETCH_FAKE_TEST_BIN", os.Args[0])
	t.Setenv("FLETCH_FAKE_VITE", mode)
	t.Setenv("FLETCH_FAKE_VITE_LOG", filepath.Join(t.TempDir(), "fake-vite.log"))
	return logFile
}

func fakeShim(name string) string {
	return "#!/bin/sh\nprintf '%s\\n' \"" + name + " $*\" >> \"$FLETCH_FAKE_RUNTIME_LOG\"\nexec \"$FLETCH_FAKE_TEST_BIN\" '-test.run=^TestFakeVite$' -- \"$@\"\n"
}

func runtimeLog(t *testing.T, logFile string) string {
	t.Helper()
	b, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("no runtime ran: %v", err)
	}
	return strings.TrimSpace(string(b))
}

func TestViteBuildRuntime(t *testing.T) {
	for _, tc := range []struct {
		name     string
		lockfile string
		local    bool
		opts     []pipeline.ViteOption
		want     string
	}{
		{name: "bun.lock", lockfile: "bun.lock", want: "bun x --bun vite build --outDir"},
		{name: "bun.lockb", lockfile: "bun.lockb", want: "bun x --bun vite build --outDir"},
		{name: "pnpm-lock.yaml", lockfile: "pnpm-lock.yaml", want: "pnpm exec vite build --outDir"},
		{name: "package-lock.json", lockfile: "package-lock.json", want: "npx --no vite build --outDir"},
		{name: "package-lock.json with node_modules", lockfile: "package-lock.json", local: true, want: "local-vite build --outDir"},
		{name: "no lockfile", local: true, want: "local-vite build --outDir"},
		{name: "explicit pnpm over bun.lock", lockfile: "bun.lock", opts: []pipeline.ViteOption{pipeline.ViteRuntime("pnpm")}, want: "pnpm exec vite build --outDir"},
		{name: "explicit bun over node_modules", local: true, opts: []pipeline.ViteOption{pipeline.ViteRuntime("bun")}, want: "bun x --bun vite build --outDir"},
		{name: "explicit npm", opts: []pipeline.ViteOption{pipeline.ViteRuntime("npm")}, want: "npx --no vite build --outDir"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logFile := fakeRuntimes(t, "ok", "bun", "pnpm", "npx")
			root := t.TempDir()
			if tc.lockfile != "" {
				writeFile(t, filepath.Join(root, tc.lockfile), "")
			}
			if tc.local {
				writeFile(t, filepath.Join(root, "node_modules", ".bin", "vite"), fakeShim("local-vite"))
			}
			m, err := pipeline.NewVite(root, tc.opts...).Build(context.Background(), t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if got := runtimeLog(t, logFile); !strings.HasPrefix(got, tc.want) {
				t.Fatalf("ran %q, want %q...", got, tc.want)
			}
			if m.Entries["src/main.ts"].URL != "/assets/main-AbC1.js" {
				t.Fatalf("build output not read: %+v", m.Entries["src/main.ts"])
			}
		})
	}
}

func TestViteCommandOverridesRuntime(t *testing.T) {
	logFile := fakeRuntimes(t, "ok", "bun", "custom")
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "bun.lock"), "")
	p := pipeline.NewVite(root, pipeline.ViteRuntime("bun"), pipeline.ViteCommand("custom", "vite", "build"))
	if _, err := p.Build(context.Background(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got := runtimeLog(t, logFile); !strings.HasPrefix(got, "custom vite build --outDir") {
		t.Fatalf("ran %q, want the ViteCommand", got)
	}
}

func TestViteRuntimeErrors(t *testing.T) {
	fakeRuntimes(t, "ok")
	for _, tc := range []struct {
		name     string
		lockfile string
		opts     []pipeline.ViteOption
		want     string
	}{
		{name: "bun missing", opts: []pipeline.ViteOption{pipeline.ViteRuntime("bun")}, want: "pipeline: vite build: runtime bun needs bun on PATH"},
		{name: "pnpm from lockfile missing", lockfile: "pnpm-lock.yaml", want: "runtime pnpm needs pnpm on PATH"},
		{name: "npm without node_modules or npx", opts: []pipeline.ViteOption{pipeline.ViteRuntime("npm")}, want: "runtime npm needs npx on PATH"},
		{name: "unknown", opts: []pipeline.ViteOption{pipeline.ViteRuntime("yarn")}, want: `unknown runtime "yarn": use one of npm, pnpm, bun`},
		{name: "auto without vite", want: "and no vite on PATH: install the packages in"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if tc.lockfile != "" {
				writeFile(t, filepath.Join(root, tc.lockfile), "")
			}
			_, err := pipeline.NewVite(root, tc.opts...).Build(context.Background(), t.TempDir())
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestViteStartUsesTheRuntime(t *testing.T) {
	logFile := fakeRuntimes(t, "dev", "pnpm")
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "pnpm-lock.yaml"), "")
	port := freePort(t)
	p := pipeline.NewVite(root, pipeline.ViteDevServer("http://127.0.0.1:"+port))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatal(err)
	}
	p.Close()
	if got, want := runtimeLog(t, logFile), "pnpm exec vite --port "+port+" --strictPort"; got != want {
		t.Fatalf("dev server ran %q, want %q", got, want)
	}

	t.Setenv("PATH", t.TempDir())
	err := pipeline.NewVite(root, pipeline.ViteDevServer("http://127.0.0.1:"+freePort(t))).Start(ctx)
	if err == nil || !strings.Contains(err.Error(), "pipeline: vite dev server: runtime pnpm needs pnpm on PATH") {
		t.Fatalf("Start without pnpm: %v", err)
	}
}
