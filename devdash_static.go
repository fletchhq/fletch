package fletch

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
)

// staticExportFile is where the static exporter keeps its last report.
const staticExportFile = ".fletch/static/last-export.json"

// staticReportLimit bounds how much of the report file the dashboard reads.
const staticReportLimit = 16 << 20

type staticReport struct {
	Target    string           `json:"target"`
	URL       string           `json:"url"`
	Base      string           `json:"base"`
	Out       string           `json:"out"`
	DryRun    bool             `json:"dry_run"`
	CSP       string           `json:"csp"`
	Pages     []staticPage     `json:"pages"`
	Files     []staticFile     `json:"files"`
	Redirects []staticRedirect `json:"redirects"`
	Headers   []staticHeader   `json:"headers"`
	Diags     []staticDiag     `json:"diagnostics"`
	Notes     []string         `json:"notes"`
	Timings   struct {
		PlanMS   float64 `json:"plan_ms"`
		RenderMS float64 `json:"render_ms"`
		WriteMS  float64 `json:"write_ms"`
		TotalMS  float64 `json:"total_ms"`
	} `json:"timings"`
}

type staticPage struct {
	URL    string `json:"url"`
	File   string `json:"file"`
	Route  string `json:"route,omitempty"`
	Source string `json:"source,omitempty"`
}

type staticFile struct {
	Path  string `json:"path"`
	Kind  string `json:"kind"`
	Bytes int    `json:"bytes"`
}

type staticRedirect struct {
	From   string `json:"from"`
	To     string `json:"to"`
	Status int    `json:"status"`
}

type staticHeader struct {
	Path    string `json:"path"`
	Headers []struct {
		Name  string `json:"name"`
		Value string `json:"value"`
	} `json:"headers"`
}

type staticDiag struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Path     string `json:"path"`
	Route    string `json:"route"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Message  string `json:"message"`
	Hint     string `json:"hint"`
	Allowed  bool   `json:"allowed"`
}

// staticExport answers GET /api/static with a summary of the last static export
// the app's directory holds, or {"available":false} when there is none.
func (d *dashboard) staticExport(w http.ResponseWriter, _ *http.Request) {
	out, err := readStaticExport(staticExportFile)
	if err != nil {
		dashError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeDashJSON(w, http.StatusOK, out)
}

func readStaticExport(path string) (map[string]any, error) {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{"available": false, "path": filepath.ToSlash(path)}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, staticReportLimit+1))
	if err != nil {
		return nil, err
	}
	bad := func(msg string) map[string]any {
		return map[string]any{"available": false, "path": filepath.ToSlash(path), "error": msg}
	}
	if len(raw) > staticReportLimit {
		return bad("the report is larger than the dashboard reads"), nil
	}
	var rep staticReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		return bad("the report is not valid JSON: " + err.Error()), nil
	}
	var total int
	for _, fl := range rep.Files {
		total += fl.Bytes
	}
	counts := map[string]int{"error": 0, "warning": 0, "info": 0}
	diags := rep.Diags
	if diags == nil {
		diags = []staticDiag{}
	}
	for _, dg := range diags {
		counts[dg.Severity]++
	}
	headerRules := rep.Headers
	if headerRules == nil {
		headerRules = []staticHeader{}
	}
	return map[string]any{
		"available":   true,
		"path":        filepath.ToSlash(path),
		"exported_at": st.ModTime().UTC(),
		"target":      rep.Target,
		"url":         rep.URL,
		"base":        rep.Base,
		"out":         rep.Out,
		"dry_run":     rep.DryRun,
		"csp":         rep.CSP,
		"pages":       orEmpty(rep.Pages),
		"files":       orEmpty(rep.Files),
		"redirects":   orEmpty(rep.Redirects),
		"headers":     headerRules,
		"counts": map[string]int{
			"pages": len(rep.Pages), "files": len(rep.Files), "redirects": len(rep.Redirects), "headers": len(rep.Headers),
		},
		"total_bytes": total,
		"duration_ms": rep.Timings.TotalMS,
		"timings":     rep.Timings,
		"diagnostics": diags,
		"severities":  counts,
		"notes":       orEmpty(rep.Notes),
	}, nil
}
