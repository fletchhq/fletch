package pipeline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/assets"
)

const viteAssetsDir = "assets"

type viteConfig struct {
	command    []string
	devCommand []string
	devServer  string
	devLog     io.Writer
}

// ViteOption configures NewVite.
type ViteOption func(*viteConfig)

// ViteCommand replaces the build command, such as ViteCommand("npx",
// "vite", "build"). The pipeline appends the flags that fix the output
// layout: --outDir, --emptyOutDir, --manifest, --base /, and
// --assetsDir assets.
func ViteCommand(name string, args ...string) ViteOption {
	return func(c *viteConfig) { c.command = append([]string{name}, args...) }
}

// ViteDevServer sets the Vite dev server DevHandler proxies to. Default:
// http://localhost:5173.
func ViteDevServer(baseURL string) ViteOption {
	return func(c *viteConfig) { c.devServer = baseURL }
}

// ViteDevCommand replaces the command Start runs, such as
// ViteDevCommand("npx", "vite"). The pipeline appends --port with the dev
// server's port and --strictPort. Default: root/node_modules/.bin/vite, or
// vite from PATH.
func ViteDevCommand(name string, args ...string) ViteOption {
	return func(c *viteConfig) { c.devCommand = append([]string{name}, args...) }
}

// ViteDevLog sends the output of the dev server Start runs to w. Default:
// discarded.
func ViteDevLog(w io.Writer) ViteOption {
	return func(c *viteConfig) { c.devLog = w }
}

// VitePipeline is the build half of assets.Vite: it runs vite build and
// turns Vite's output into Fletch's layout, adding SRI and .br/.gz
// siblings.
type VitePipeline struct {
	root       string
	command    []string
	devCommand []string
	devServer  string
	devLog     io.Writer

	startTimeout time.Duration
	devMu        sync.Mutex
	devCancel    context.CancelFunc
	devDone      chan struct{}

	emitMu sync.Mutex
}

var _ Pipeline = (*VitePipeline)(nil)

// NewVite returns the Vite pipeline for the Vite project in root, such as
// "web". By default it runs root/node_modules/.bin/vite, or vite from PATH,
// with the build subcommand. Plugin artifacts from Emit are kept in
// root/gen.
func NewVite(root string, opts ...ViteOption) *VitePipeline {
	cfg := viteConfig{devServer: "http://localhost:5173"}
	for _, o := range opts {
		o(&cfg)
	}
	return &VitePipeline{
		root: root, command: cfg.command, devCommand: cfg.devCommand,
		devServer: cfg.devServer, devLog: cfg.devLog, startTimeout: 30 * time.Second,
	}
}

// Build implements Pipeline. Files Vite writes under assets/ are written to
// dst without that prefix, so the URL /assets/<name> that Vite's own code
// uses with base "/" is the file dst/<name>. Files outside assets/, such
// as Vite's public directory, are not part of the output. Vite's manifest
// is kept as vite-manifest.json for the runtime's entry tags; manifest.json
// maps both Vite's source keys and the output paths to the built files.
func (p *VitePipeline) Build(ctx context.Context, dst string) (*assets.Manifest, error) {
	out, err := os.MkdirTemp("", "fletch-vite-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(out)
	if err := p.run(ctx, out); err != nil {
		return nil, err
	}
	raw, chunks, err := readViteManifest(out)
	if err != nil {
		return nil, err
	}

	m := &assets.Manifest{Entries: map[string]assets.Asset{}, Built: time.Now().UTC().Format(time.RFC3339)}
	var files []built
	add := func(f File, finalName string) {
		integrity := sri(f.Data)
		files = append(files, built{file: f, finalName: finalName, integrity: integrity})
		m.Entries[f.Path] = assets.Asset{Logical: f.Path, URL: urlPrefix + escapePath(finalName), Integrity: integrity, ContentType: contentType(f)}
	}
	outputs, err := viteOutputs(out)
	if err != nil {
		return nil, err
	}
	for _, f := range outputs {
		add(f, strings.TrimPrefix(f.Path, viteAssetsDir+"/"))
	}
	keys := make([]string, 0, len(chunks))
	for k := range chunks {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, key := range keys {
		c := chunks[key]
		for _, f := range append([]string{c.File}, c.CSS...) {
			if _, ok := m.Entries[f]; !ok {
				return nil, fmt.Errorf("pipeline: vite: manifest entry %s names %s, which vite build did not write under %s/", key, f, viteAssetsDir)
			}
		}
		a := m.Entries[c.File]
		a.Logical = key
		m.Entries[key] = a
	}

	src, err := os.OpenRoot(p.root)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	seen := map[string]bool{}
	for _, b := range files {
		seen[b.finalName] = true
	}
	var genErr error
	err = addGenerated(src, func(f File, finalName string) {
		if seen[finalName] && genErr == nil {
			genErr = fmt.Errorf("pipeline: vite: %s is both a vite output and a plugin artifact", finalName)
		}
		add(f, finalName)
	})
	if err == nil {
		err = genErr
	}
	if err != nil {
		return nil, err
	}

	if err := os.MkdirAll(dst, 0o755); err != nil {
		return nil, err
	}
	dstRoot, err := os.OpenRoot(dst)
	if err != nil {
		return nil, err
	}
	defer dstRoot.Close()
	for _, b := range files {
		if err := writeBuilt(dstRoot, b); err != nil {
			return nil, err
		}
	}
	mj, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := writeFile(dstRoot, assets.ManifestFile, mj); err != nil {
		return nil, err
	}
	if err := writeFile(dstRoot, assets.ViteManifestFile, raw); err != nil {
		return nil, err
	}
	return m, nil
}

func (p *VitePipeline) run(ctx context.Context, outDir string) error {
	command := p.command
	if len(command) == 0 {
		command = []string{p.viteBinary(), "build"}
	}
	args := append(command[1:len(command):len(command)],
		"--outDir", outDir, "--emptyOutDir", "--manifest", "--base", "/", "--assetsDir", viteAssetsDir)
	cmd := exec.CommandContext(ctx, command[0], args...)
	cmd.Dir = p.root
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pipeline: vite: %s: %w: %s", strings.Join(command, " "), err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

// viteBinary prefers the project's own Vite. The path is absolute because
// cmd.Dir would otherwise change what a relative path names.
func (p *VitePipeline) viteBinary() string {
	local, err := filepath.Abs(filepath.Join(p.root, "node_modules", ".bin", "vite"))
	if err == nil {
		if found, err := exec.LookPath(local); err == nil {
			return found
		}
	}
	return "vite"
}

type viteChunk struct {
	File string   `json:"file"`
	CSS  []string `json:"css"`
}

// readViteManifest reads Vite's manifest: .vite/manifest.json since Vite 5,
// manifest.json before.
func readViteManifest(outDir string) ([]byte, map[string]viteChunk, error) {
	var raw []byte
	var err error
	for _, name := range []string{filepath.Join(".vite", "manifest.json"), "manifest.json"} {
		raw, err = os.ReadFile(filepath.Join(outDir, name))
		if err == nil || !errors.Is(err, fs.ErrNotExist) {
			break
		}
	}
	if err != nil {
		return nil, nil, fmt.Errorf("pipeline: vite: build wrote no manifest: %w", err)
	}
	var chunks map[string]viteChunk
	if err := json.Unmarshal(raw, &chunks); err != nil {
		return nil, nil, fmt.Errorf("pipeline: vite: manifest: %w", err)
	}
	return raw, chunks, nil
}

// viteOutputs reads the regular files Vite wrote under assets/, with paths
// relative to the output directory.
func viteOutputs(outDir string) ([]File, error) {
	var files []File
	fsys := os.DirFS(outDir)
	err := fs.WalkDir(fsys, viteAssetsDir, func(name string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && name == viteAssetsDir {
			return fs.SkipDir
		}
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		if _, err := outputPath(name); err != nil {
			return err
		}
		data, err := fs.ReadFile(fsys, name)
		if err != nil {
			return err
		}
		files = append(files, File{Path: name, Data: data})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("pipeline: vite: reading output: %w", err)
	}
	return files, nil
}

// Changed implements Pipeline. The browser gets updates from Vite's own
// HMR, so there is nothing for Fletch to rebuild or announce.
func (p *VitePipeline) Changed(context.Context, []string) ([]DevEvent, error) { return nil, nil }

// Emit implements Pipeline, as Default.Emit does, under root/gen.
func (p *VitePipeline) Emit(ctx context.Context, kind, ext string, data []byte) (assets.Asset, error) {
	return emit(ctx, p.root, &p.emitMu, kind, ext, data)
}

// DevHandler implements Pipeline: it proxies to the Vite dev server.
func (p *VitePipeline) DevHandler() http.Handler {
	return assets.Vite(assets.ViteDevServer(p.devServer)).Handler()
}

// Start runs the Vite dev server in root and returns once its port accepts
// connections. The server runs until ctx is done or Close is called. When
// something already listens on the dev server's port, such as a Vite the
// developer started, Start uses it and runs nothing.
func (p *VitePipeline) Start(ctx context.Context) error {
	u, err := url.Parse(p.devServer)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("pipeline: vite: dev server %q is not an http URL", p.devServer)
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	addr := net.JoinHostPort(u.Hostname(), port)

	p.devMu.Lock()
	defer p.devMu.Unlock()
	if p.devDone != nil {
		return errors.New("pipeline: vite: dev server already started")
	}
	if dialable(addr) {
		return nil
	}

	command := p.devCommand
	if len(command) == 0 {
		command = []string{p.viteBinary()}
	}
	args := append(command[1:len(command):len(command)], "--port", port, "--strictPort")
	runCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(runCtx, command[0], args...)
	cmd.Dir = p.root
	cmd.Cancel = func() error {
		if runtime.GOOS == "windows" {
			return cmd.Process.Kill()
		}
		return cmd.Process.Signal(os.Interrupt)
	}
	cmd.WaitDelay = 5 * time.Second
	tail := &tailBuffer{max: 4096}
	out := io.Writer(tail)
	if p.devLog != nil {
		out = io.MultiWriter(p.devLog, tail)
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		cancel()
		return fmt.Errorf("pipeline: vite: %s: %w", strings.Join(command, " "), err)
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()

	deadline := time.NewTimer(p.startTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for !dialable(addr) {
		select {
		case <-done:
			cancel()
			return fmt.Errorf("pipeline: vite: dev server %s exited before listening on %s: %v: %s", strings.Join(command, " "), addr, waitErr, strings.TrimSpace(tail.String()))
		case <-deadline.C:
			cancel()
			<-done
			return fmt.Errorf("pipeline: vite: dev server %s did not listen on %s within %s: %s", strings.Join(command, " "), addr, p.startTimeout, strings.TrimSpace(tail.String()))
		case <-tick.C:
		}
	}
	p.devCancel, p.devDone = cancel, done
	return nil
}

// Close stops the dev server Start ran and waits for it to exit.
func (p *VitePipeline) Close() error {
	p.devMu.Lock()
	cancel, done := p.devCancel, p.devDone
	p.devMu.Unlock()
	if cancel != nil {
		cancel()
		<-done
	}
	return nil
}

func dialable(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// tailBuffer keeps the last max bytes written, for error messages.
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf bytes.Buffer
}

func (t *tailBuffer) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf.Write(b)
	if extra := t.buf.Len() - t.max; extra > 0 {
		t.buf.Next(extra)
	}
	return len(b), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.buf.String()
}
