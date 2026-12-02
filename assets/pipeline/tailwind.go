package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

// TailwindVersion is the pinned Tailwind CSS standalone CLI.
const TailwindVersion = "4.3.5"

// tailwindChecksums are the SHA-256 sums of the v4.3.5 release assets, keyed
// by GOOS/GOARCH. A downloaded or cached binary that does not match is
// never run.
var tailwindChecksums = map[string]string{
	"darwin/arm64":  "f3f4f5d1727e2b693b8f1c9a1492b5dd87008c86ea286bee1589cb458e6235fc",
	"darwin/amd64":  "a63702686a3ed048b3135d84a73be49ea9d47f880c9b20e54b3ef60934ad8cdf",
	"linux/amd64":   "e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc",
	"linux/arm64":   "ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad",
	"windows/amd64": "2803583268c53f4713e89943e211081fddb186c0a4a7d07b5c342c6ae853ec95",
}

const (
	tailwindReleases = "https://github.com/tailwindlabs/tailwindcss/releases/download"
	maxTailwindBytes = 512 << 20
)

func tailwindAsset(platform string) string {
	goos, goarch, _ := strings.Cut(platform, "/")
	osName := map[string]string{"darwin": "macos", "linux": "linux", "windows": "windows"}[goos]
	arch := map[string]string{"amd64": "x64", "arm64": "arm64"}[goarch]
	name := "tailwindcss-" + osName + "-" + arch
	if goos == "windows" {
		name += ".exe"
	}
	return name
}

// TailwindOption configures Tailwind.
type TailwindOption func(*tailwind)

// TailwindMirror downloads release assets from baseURL instead of GitHub.
// The URL of an asset is baseURL/v<version>/<asset>. Checksums still apply.
func TailwindMirror(baseURL string) TailwindOption {
	return func(t *tailwind) { t.baseURL = strings.TrimRight(baseURL, "/") }
}

// TailwindCacheDir keeps the binary in dir/tailwind-<version>/ instead of
// the user cache directory.
func TailwindCacheDir(dir string) TailwindOption { return func(t *tailwind) { t.cacheDir = dir } }

// TailwindPin uses another release, with its SHA-256 sums keyed by
// GOOS/GOARCH.
func TailwindPin(version string, checksums map[string]string) TailwindOption {
	return func(t *tailwind) { t.version, t.checksums = version, checksums }
}

type tailwind struct {
	root      string
	version   string
	checksums map[string]string
	baseURL   string
	cacheDir  string
	platform  string

	mu sync.Mutex
}

// Tailwind returns the CSS transformer. It runs the pinned Tailwind
// standalone CLI from the app root (the parent of root), so Tailwind scans
// the app's templates for classes. The stylesheets it compiles come from
// Input.Src, staged into a private directory. The CLI is downloaded on first use, and
// every run executes a private copy whose SHA-256 is checked as it is
// copied from the cache.
func Tailwind(root string, opts ...TailwindOption) Transformer {
	t := &tailwind{
		root:      root,
		version:   TailwindVersion,
		checksums: tailwindChecksums,
		baseURL:   tailwindReleases,
		platform:  runtime.GOOS + "/" + runtime.GOARCH,
	}
	for _, o := range opts {
		o(t)
	}
	return t
}

func (t *tailwind) Name() string { return "tailwind" }

func (t *tailwind) Match(logical string) bool { return path.Ext(logical) == ".css" }

func (t *tailwind) Transform(ctx context.Context, in Input) (Output, error) {
	bin, want, err := t.binary(ctx)
	if err != nil {
		return Output{}, err
	}
	absRoot, err := filepath.Abs(t.root)
	if err != nil {
		return Output{}, err
	}
	tmp, err := os.MkdirTemp("", "fletch-tailwind-")
	if err != nil {
		return Output{}, err
	}
	defer os.RemoveAll(tmp)
	exe, err := stageVerified(bin, want, tmp)
	if err != nil {
		return Output{}, err
	}
	input, err := stageCSS(in, filepath.Join(tmp, "src"))
	if err != nil {
		return Output{}, err
	}
	outFile := filepath.Join(tmp, "out.css")
	args := []string{"--input", input, "--output", outFile}
	if in.Mode == Prod {
		args = append(args, "--minify")
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir = filepath.Dir(absRoot)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return Output{}, fmt.Errorf("tailwind %s: %w: %s", t.version, err, strings.TrimSpace(stderr.String()))
	}
	css, err := os.ReadFile(outFile)
	if err != nil {
		return Output{}, fmt.Errorf("tailwind wrote no output: %w", err)
	}
	return Output{Files: []File{{Path: in.Logical, Data: css, ContentType: "text/css; charset=utf-8"}}, Deps: []string{in.Logical}}, nil
}

// stageCSS copies the stylesheets in in.Src into dir, keeping their layout
// so relative @import works, and returns the staged path of in.Logical.
// Tailwind reads only these copies, never the asset sources on disk.
func stageCSS(in Input, dir string) (string, error) {
	if in.Src == nil {
		return "", fmt.Errorf("tailwind: no source filesystem for %s", in.Logical)
	}
	err := fs.WalkDir(in.Src, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if name != "." && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || path.Ext(name) != ".css" {
			return nil
		}
		data, err := fs.ReadFile(in.Src, name)
		if err != nil {
			return err
		}
		dst := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o600)
	})
	if err != nil {
		return "", fmt.Errorf("tailwind: staging sources: %w", err)
	}
	staged := filepath.Join(dir, filepath.FromSlash(in.Logical))
	if _, err := os.Stat(staged); err != nil {
		return "", fmt.Errorf("tailwind: %s is not in the asset sources", in.Logical)
	}
	return staged, nil
}

// binary returns the cached CLI path and its pinned SHA-256, downloading
// and verifying the CLI if it is not cached. The cached file is not trusted:
// stageVerified checks it again on every run.
func (t *tailwind) binary(ctx context.Context) (bin, want string, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	want, ok := t.checksums[t.platform]
	if !ok {
		var platforms []string
		for p := range t.checksums {
			platforms = append(platforms, p)
		}
		sort.Strings(platforms)
		return "", "", fmt.Errorf("tailwind %s has no pinned binary for %s; pinned: %s", t.version, t.platform, strings.Join(platforms, ", "))
	}
	dir := t.cacheDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", "", fmt.Errorf("tailwind: %w", err)
		}
		dir = filepath.Join(base, "fletch")
	}
	asset := tailwindAsset(t.platform)
	bin = filepath.Join(dir, "tailwind-"+t.version, asset)
	if _, err := os.Stat(bin); err == nil {
		return bin, want, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	if err := t.download(ctx, asset, bin, want); err != nil {
		return "", "", err
	}
	return bin, want, nil
}

// stageVerified copies the cached CLI into the private directory dir,
// hashing what it copies, and returns the copy only when it matches want.
// The copy is what runs, so a cache file changed after any earlier check is
// never executed.
func stageVerified(bin, want, dir string) (string, error) {
	src, err := os.Open(bin)
	if err != nil {
		return "", err
	}
	defer src.Close()
	exe := filepath.Join(dir, filepath.Base(bin))
	dst, err := os.OpenFile(exe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(dst, h), io.LimitReader(src, maxTailwindBytes+1))
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("tailwind: staging %s: %w", bin, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); n > maxTailwindBytes || got != want {
		os.Remove(bin)
		return "", fmt.Errorf("tailwind: cached %s has SHA-256 %s, want %s; removed it, run again to download a fresh copy", bin, got, want)
	}
	return exe, nil
}

func (t *tailwind) download(ctx context.Context, asset, bin, want string) error {
	url := t.baseURL + "/v" + t.version + "/" + asset
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("tailwind: downloading %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("tailwind: downloading %s: %s", url, resp.Status)
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(bin), ".download-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, maxTailwindBytes+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("tailwind: downloading %s: %w", url, err)
	}
	if n > maxTailwindBytes {
		return fmt.Errorf("tailwind: %s is over %d bytes", url, maxTailwindBytes)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("tailwind: %s has SHA-256 %s, want %s; refusing to run it", url, got, want)
	}
	if err := os.Chmod(tmp.Name(), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), bin)
}
