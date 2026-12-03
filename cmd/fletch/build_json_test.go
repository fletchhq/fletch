package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func jsonError(t *testing.T, stdout string) ax.ToolError {
	t.Helper()
	var e struct {
		Error *ax.ToolError `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &e); err != nil || e.Error == nil {
		t.Fatalf("stdout is not a JSON error: %v\n%s", err, stdout)
	}
	return *e.Error
}

func TestBuildJSONErrorOutsideAnApp(t *testing.T) {
	t.Chdir(t.TempDir())
	stdout, stderr, code := runCLI(t, "build", "--json")
	if e := jsonError(t, stdout); code != 1 || stderr != "" || e.Code != "no_app" || e.Hint == "" {
		t.Fatalf("exit %d %+v %q", code, e, stderr)
	}
}

func TestBuildJSONErrorFromGoBuild(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": "package main\n\nimport \"github.com/fletchhq/fletch\"\n\nfunc main() { fletch.New().Main(nil); undefined() }\n"})
	stdout, _, code := runCLI(t, "build", "--json", "--skip-assets")
	if e := jsonError(t, stdout); code != 1 || e.Code != "go_build_failed" || !strings.Contains(e.Message, "undefined") {
		t.Fatalf("exit %d %+v", code, e)
	}
}
