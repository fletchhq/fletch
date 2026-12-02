package pipeline

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

	mu       sync.Mutex
	verified string
}

// Tailwind returns the CSS transformer. It runs the pinned Tailwind
// standalone CLI from the app root (the parent of root), so Tailwind scans
// the app's templates for classes. The CLI is downloaded on first use and
// its SHA-256 checked before every first run in a process.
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
	bin, err := t.binary(ctx)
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
	outFile := filepath.Join(tmp, "out.css")
	args := []string{"--input", filepath.Join(absRoot, filepath.FromSlash(in.Logical)), "--output", outFile}
	if in.Mode == Prod {
		args = append(args, "--minify")
	}
	cmd := exec.CommandContext(ctx, bin, args...)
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

// binary returns the path of a verified CLI, downloading it if needed.
func (t *tailwind) binary(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.verified != "" {
		return t.verified, nil
	}
	want, ok := t.checksums[t.platform]
	if !ok {
		var platforms []string
		for p := range t.checksums {
			platforms = append(platforms, p)
		}
		sort.Strings(platforms)
		return "", fmt.Errorf("tailwind %s has no pinned binary for %s; pinned: %s", t.version, t.platform, strings.Join(platforms, ", "))
	}
	dir := t.cacheDir
	if dir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("tailwind: %w", err)
		}
		dir = filepath.Join(base, "fletch")
	}
	asset := tailwindAsset(t.platform)
	bin := filepath.Join(dir, "tailwind-"+t.version, asset)

	if got, err := fileSHA256(bin); err == nil {
		if got != want {
			os.Remove(bin)
			return "", fmt.Errorf("tailwind: cached %s has SHA-256 %s, want %s; removed it, run again to download a fresh copy", bin, got, want)
		}
		t.verified = bin
		return bin, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if err := t.download(ctx, asset, bin, want); err != nil {
		return "", err
	}
	t.verified = bin
	return bin, nil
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

func fileSHA256(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
