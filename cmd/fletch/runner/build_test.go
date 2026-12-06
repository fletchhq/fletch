package runner

import (
	"debug/buildinfo"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBuildCompilesWithCGODisabled(t *testing.T) {
	dir := fletchApp(t, map[string]string{"main.go": appMain})
	out := filepath.Join(dir, "out", exeName("myapp"))
	stdout, stderr, code := runCLI(t, "build", "-o", out)
	if code != 0 {
		t.Fatalf("fletch build: exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "built ") || !strings.Contains(stdout, "CGO_ENABLED=0") {
		t.Errorf("summary = %q", stdout)
	}
	info, err := buildinfo.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range info.Settings {
		if s.Key == "CGO_ENABLED" && s.Value != "0" {
			t.Errorf("CGO_ENABLED = %s, want 0", s.Value)
		}
	}
}

func TestBuildJSON(t *testing.T) {
	dir := fletchApp(t, map[string]string{"main.go": appMain})
	out := filepath.Join(dir, "bin", exeName("app"))
	stdout, stderr, code := runCLI(t, "build", "--json", "--skip-assets", "--tags", "extra", "--ldflags", "-s -w", "--out", out)
	if code != 0 {
		t.Fatalf("fletch build --json: exit %d\n%s\n%s", code, stdout, stderr)
	}
	var res buildResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if res.Binary != out || res.SizeBytes <= 0 || res.CGO || res.OS != runtime.GOOS || res.Arch != runtime.GOARCH || res.Tags != "extra" || res.LDFlags != "-s -w" {
		t.Errorf("result = %+v", res)
	}
	if st, err := os.Stat(out); err != nil || st.Size() != res.SizeBytes {
		t.Errorf("binary: %v", err)
	}
}

func TestBuildCrossCompileAndDefaultOutput(t *testing.T) {
	dir := fletchApp(t, map[string]string{"main.go": appMain})
	stdout, stderr, code := runCLI(t, "build", "--os", "linux", "--arch", "arm64", "--json")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	var res buildResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(dir, "bin", filepath.Base(dir)); res.Binary != want || res.OS != "linux" || res.Arch != "arm64" {
		t.Errorf("result = %+v, want binary %s", res, want)
	}
}

func TestBuildOutsideAnApp(t *testing.T) {
	t.Chdir(t.TempDir())
	if _, stderr, code := runCLI(t, "build"); code != 1 || !strings.Contains(stderr, "app root") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
}
