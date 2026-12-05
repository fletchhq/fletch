package main

import (
	"os"
	"strings"
	"testing"
)

func TestMakeAIPartsCompile(t *testing.T) {
	root := scaffoldRoot(t)
	dir := t.TempDir() + "/helper"
	if out, errOut, code := runCLI(t, "new", "helper", "--dir", dir, "--module", "example.com/helper", "--fletch-path", root, "--template", "agent"); code != 0 {
		t.Fatalf("new: exit %d %s %s", code, out, errOut)
	}
	tidyScaffold(t, dir)
	syncAIKitSkills(t, dir)
	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=readonly")

	for kind, file := range map[string]string{
		"agent":      "modules/assistant/agent_triage.go",
		"tool":       "modules/assistant/tool_triage.go",
		"eval":       "modules/assistant/evals/triage_eval_test.go",
		"mcp-server": "modules/assistant/mcp_triage.go",
	} {
		if r := mustMake(t, kind, "triage"); !contains(r.Files, file) {
			t.Errorf("make %s wrote %v, want %s", kind, r.Files, file)
		}
	}
	if b, _ := os.ReadFile("modules/assistant/evals/triage_eval_test.go"); !strings.HasPrefix(string(b), "//go:build eval\n") {
		t.Errorf("the eval is not behind the eval tag:\n%s", b)
	}
	mcpGo, _ := os.ReadFile("modules/assistant/mcp_triage.go")
	for _, want := range []string{`os.Getenv("TRIAGE_MCP_TOKEN")`, "subtle.ConstantTimeCompare", `"/mcp/triage"`, "NeedsApproval"} {
		if !strings.Contains(string(mcpGo), want) {
			t.Errorf("mcp_triage.go lacks %s", want)
		}
	}

	// Use what was made, so vet sees every generated function called.
	use := "package assistant\n\nimport (\n\t\"github.com/fletchhq/fletch\"\n\t\"github.com/fletchhq/aikit/agent\"\n)\n\nfunc useTriage(a *fletch.App) error {\n\tmountTriageMCP(a, TriageTool())\n\t_, err := NewTriageAgent(offline{}, agent.MemoryStore(), TriageTool())\n\treturn err\n}\n"
	if err := os.WriteFile("modules/assistant/use_triage.go", []byte(use), 0o644); err != nil {
		t.Fatal(err)
	}
	goIn(t, dir, "vet", "./...")
	goIn(t, dir, "vet", "-tags", "eval", "./modules/assistant/evals/")
	if out, errOut, code := runCLI(t, "check", "--json", "--go=false"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("fletch check: exit %d %s %s", code, out, errOut)
	}

	if _, errOut, code := runCLI(t, "make", "tool", "triage"); code != 1 || !strings.Contains(errOut, "exists") {
		t.Errorf("make tool twice: exit %d %s", code, errOut)
	}
	if _, errOut, code := runCLI(t, "make", "eval", "x", "--module", "home"); code != 1 || !strings.Contains(errOut, "NewAgent") {
		t.Errorf("make eval in a module with no agent: exit %d %s", code, errOut)
	}
	if _, errOut, code := runCLI(t, "make", "agent", "x", "--module", "nope"); code != 1 || !strings.Contains(errOut, `no module "nope"`) {
		t.Errorf("make agent in a missing module: exit %d %s", code, errOut)
	}
}
