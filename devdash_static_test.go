package fletch

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type staticPayload struct {
	Available bool           `json:"available"`
	Error     string         `json:"error"`
	Target    string         `json:"target"`
	URL       string         `json:"url"`
	CSP       string         `json:"csp"`
	Total     int            `json:"total_bytes"`
	Duration  float64        `json:"duration_ms"`
	Counts    map[string]int `json:"counts"`
	Sev       map[string]int `json:"severities"`
	Diags     []staticDiag   `json:"diagnostics"`
	Pages     []staticPage   `json:"pages"`
}

func TestDevDashStaticMissingFile(t *testing.T) {
	clearDevEnv(t)
	t.Chdir(t.TempDir())
	s := newDashServer(t, New())
	var got staticPayload
	s.json(http.MethodGet, "/api/static", nil, 200, &got)
	if got.Available || got.Error != "" {
		t.Fatalf("payload = %+v, want available=false without an error", got)
	}
}

func TestDevDashStaticPopulated(t *testing.T) {
	clearDevEnv(t)
	t.Chdir(t.TempDir())
	if err := os.MkdirAll(filepath.Dir(staticExportFile), 0o755); err != nil {
		t.Fatal(err)
	}
	report := `{
  "target": "cloudflare", "url": "https://example.com", "out": "dist", "csp": "global",
  "pages": [{"url": "/", "file": "index.html", "route": "home.index", "source": "route"}],
  "files": [{"path": "index.html", "kind": "page", "bytes": 1200, "sha256": "x"}, {"path": "site.css", "kind": "public", "bytes": 800, "sha256": "y"}],
  "redirects": [{"from": "/home", "to": "/", "status": 301}],
  "headers": [{"path": "/*", "headers": [{"name": "X-Frame-Options", "value": "DENY"}]}],
  "diagnostics": [
    {"code": "S005", "severity": "error", "path": "/", "message": "broken link", "hint": "fix the href", "file": "", "line": 0, "col": 0},
    {"code": "S014", "severity": "info", "message": "header lost", "file": "", "line": 0, "col": 0}
  ],
  "timings": {"plan_ms": 1, "render_ms": 2, "write_ms": 3, "total_ms": 6.5}
}`
	if err := os.WriteFile(staticExportFile, []byte(report), 0o644); err != nil {
		t.Fatal(err)
	}
	s := newDashServer(t, New())
	var got staticPayload
	s.json(http.MethodGet, "/api/static", nil, 200, &got)
	if !got.Available || got.Target != "cloudflare" || got.URL != "https://example.com" || got.CSP != "global" {
		t.Fatalf("payload = %+v", got)
	}
	if got.Total != 2000 || got.Duration != 6.5 {
		t.Errorf("total %d, duration %v, want 2000 and 6.5", got.Total, got.Duration)
	}
	if got.Counts["pages"] != 1 || got.Counts["files"] != 2 || got.Counts["redirects"] != 1 || got.Counts["headers"] != 1 {
		t.Errorf("counts = %v", got.Counts)
	}
	if len(got.Diags) != 2 || got.Diags[0].Code != "S005" || got.Diags[0].Hint != "fix the href" || got.Diags[0].Path != "/" {
		t.Errorf("diagnostics = %+v", got.Diags)
	}
	if got.Sev["error"] != 1 || got.Sev["info"] != 1 {
		t.Errorf("severities = %v", got.Sev)
	}
}

func TestDevDashStaticBadReport(t *testing.T) {
	clearDevEnv(t)
	t.Chdir(t.TempDir())
	_ = os.MkdirAll(filepath.Dir(staticExportFile), 0o755)
	_ = os.WriteFile(staticExportFile, []byte("{nope"), 0o644)
	s := newDashServer(t, New())
	var got staticPayload
	s.json(http.MethodGet, "/api/static", nil, 200, &got)
	if got.Available || !strings.Contains(got.Error, "not valid JSON") {
		t.Fatalf("payload = %+v", got)
	}
}
