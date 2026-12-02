package main

import (
	"bytes"
	"encoding/json"
	"image"
	_ "image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func get(t *testing.T, srv *httptest.Server, path string) (*http.Response, []byte) {
	t.Helper()
	res, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, b
}

func TestServesCodeShot(t *testing.T) {
	srv := httptest.NewServer(newMux("assets"))
	t.Cleanup(srv.Close)
	res, body := get(t, srv, "/")
	if res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	m := regexp.MustCompile(`<img width="(\d+)" height="(\d+)" alt="Hello world in Fletch" loading="lazy" decoding="async" src="(/assets/codeshot\.[0-9a-f]{8}\.png)">`).FindSubmatch(body)
	if m == nil {
		t.Fatalf("no CodeShot <img> in\n%s", body)
	}
	res, png := get(t, srv, string(m[3]))
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "image/png" {
		t.Fatalf("asset: status %d type %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(png))
	if err != nil {
		t.Fatal(err)
	}
	if strconv.Itoa(cfg.Width) != string(m[1]) || strconv.Itoa(cfg.Height) != string(m[2]) {
		t.Fatalf("img says %sx%s, png is %dx%d", m[1], m[2], cfg.Width, cfg.Height)
	}
}

func run(t *testing.T, name string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestCompilerBinary builds crest.plugins.go into the plugin compiler the
// way the CLI does and runs a cold-plugins check against the committed
// artifacts.
func TestCompilerBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the compiler binary")
	}
	bin := filepath.Join(t.TempDir(), "compiler")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if out, err := run(t, "go", "build", "-tags", "crestbuild", "-o", bin, "./crest.plugins.go"); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	out, err := run(t, bin, "describe", "--json")
	if err != nil {
		t.Fatalf("describe: %v\n%s", err, out)
	}
	var specs []struct {
		Tag     string `json:"tag"`
		RawBody bool   `json:"raw_body"`
		Mode    string `json:"mode"`
	}
	if err := json.Unmarshal([]byte(out), &specs); err != nil || len(specs) != 1 || specs[0].Tag != "CodeShot" || !specs[0].RawBody || specs[0].Mode != "static_only" {
		t.Fatalf("describe: %v %s", err, out)
	}

	out, err = run(t, bin, "check", "--json", "--cold-plugins", "--assets", "assets", "--cache", t.TempDir(), ".")
	if err != nil || strings.TrimSpace(out) != "[]" {
		t.Fatalf("check --cold-plugins: %v\n%s", err, out)
	}
}
