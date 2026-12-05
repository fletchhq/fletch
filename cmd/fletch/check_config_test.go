package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func TestCheckReportsInvalidConfigYAML(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "app.yaml"), []byte("app:\n  name: shop\n  port: [1, 2\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config", "mail.yaml"), []byte("mail:\n  from: ${MAIL_FROM:?set MAIL_FROM}\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	t.Setenv("MAIL_FROM", "")
	os.Unsetenv("MAIL_FROM")
	diags := checkConfig(dir)
	var yamlDiag, loadDiag *ax.Diagnostic
	for i, d := range diags {
		switch d.Code {
		case codeConfigYAML:
			yamlDiag = &diags[i]
		case codeConfigLoad:
			loadDiag = &diags[i]
		}
	}
	if yamlDiag == nil || yamlDiag.File != "config/app.yaml" || yamlDiag.Line == 0 || yamlDiag.Hint == "" || yamlDiag.Severity != ax.SeverityWarning {
		t.Errorf("yaml diagnostic = %+v", yamlDiag)
	}
	if loadDiag == nil || loadDiag.File != "config/mail.yaml" || !strings.Contains(loadDiag.Message, "MAIL_FROM") {
		t.Errorf("load diagnostic = %+v", loadDiag)
	}
	if got := checkConfig(t.TempDir()); got != nil {
		t.Errorf("no config dir: %+v", got)
	}
}

func TestCheckSaysOKAndRefusesNonApps(t *testing.T) {
	fletchApp(t, map[string]string{"main.go": appMain})
	if out, errOut, code := runCLI(t, "check", "--go=false"); code != 0 || out != "ok: 0 diagnostics\n" {
		t.Fatalf("exit %d %q %s", code, out, errOut)
	}
	if err := os.MkdirAll("config", 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join("config", "app.yaml"), []byte("app: [\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	out, _, _ := runCLI(t, "check", "--json", "--go=false")
	var diags []ax.Diagnostic
	if json.Unmarshal([]byte(out), &diags) != nil || len(diags) != 1 || diags[0].Code != codeConfigYAML {
		t.Errorf("check with bad YAML:\n%s", out)
	}

	t.Chdir(t.TempDir())
	if _, errOut, code := runCLI(t, "check"); code != 1 || !strings.Contains(errOut, "no go.mod here") {
		t.Errorf("outside an app: exit %d %s", code, errOut)
	}
	out, errOut, code := runCLI(t, "check", "--json")
	var e struct{ Error ax.ToolError }
	if code != 1 || errOut != "" || json.Unmarshal([]byte(out), &e) != nil || e.Error.Code != "no_app" {
		t.Errorf("outside an app --json: exit %d %q %q", code, out, errOut)
	}
}

func TestConfigCheckJSON(t *testing.T) {
	credentialsDir(t)
	writeProject(t, map[string]string{
		"config/app.yaml":    "app:\n  url: ${NEEDED_URL_VAR:?set NEEDED_URL_VAR}\n",
		"config/broken.yaml": "a: [unclosed\n",
	})
	out, errOut, code := runCLI(t, "config", "check", "--json")
	var fail configCheckFailure
	if code != 1 || errOut != "" || json.Unmarshal([]byte(out), &fail) != nil || fail.Error.Code != "config_invalid" || len(fail.Problems) != 2 {
		t.Fatalf("exit %d out %q err %q", code, out, errOut)
	}

	t.Setenv("NEEDED_URL_VAR", "https://x")
	os.Remove("config/broken.yaml")
	out, _, code = runCLI(t, "config", "check", "--json")
	var ok configCheckResult
	if code != 0 || json.Unmarshal([]byte(out), &ok) != nil || !ok.OK || ok.Files != 1 || ok.Typed {
		t.Fatalf("exit %d out %q", code, out)
	}

	t.Chdir(t.TempDir())
	out, _, code = runCLI(t, "config", "check", "--json")
	if code != 1 || json.Unmarshal([]byte(out), &fail) != nil || !strings.Contains(strings.Join(fail.Problems, ";"), "no config/ directory") {
		t.Fatalf("no config dir: exit %d out %q", code, out)
	}
}

func TestConfigShowJSONErrors(t *testing.T) {
	credentialsDir(t)
	out, errOut, code := runCLI(t, "config", "show", "--json")
	if e := jsonError(t, out); code != 1 || errOut != "" || e.Code != "no_config" {
		t.Fatalf("exit %d %+v %q", code, e, errOut)
	}
	writeProject(t, map[string]string{"config/app.yaml": "app:\n  url: ${NEEDED_URL_VAR:?set NEEDED_URL_VAR}\n"})
	out, _, code = runCLI(t, "config", "show", "--json")
	var view configShowView
	if code != 1 || json.Unmarshal([]byte(out), &view) != nil || view.Error == nil || view.Error.Code != "config_invalid" {
		t.Fatalf("exit %d %s", code, out)
	}
}
