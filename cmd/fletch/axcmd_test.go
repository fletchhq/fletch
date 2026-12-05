package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

// TestAxSyncAgents runs the multi-agent sync on a real app: every agent's
// files appear, the choice is remembered, and no CLAUDE.md is written.
func TestAxSyncAgents(t *testing.T) {
	dir := fletchApp(t, map[string]string{"main.go": appMain})
	if _, errOut, code := runCLI(t, "ax", "sync", "--agents=claude,junie"); code != 2 || !strings.Contains(errOut, `unknown agent "junie"`) {
		t.Fatalf("bad agent: %d %s", code, errOut)
	}
	out, errOut, code := runCLI(t, "ax", "sync", "--agents=claude,cursor,codex,gemini,vscode,opencode")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, f := range []string{".fletch/ax.json", ".cursor/mcp.json", ".cursor/rules/fletch.mdc", ".codex/config.toml", ".gemini/settings.json", ".vscode/mcp.json", "opencode.json", ".claude/skills/live-components/SKILL.md", ".mcp.json"} {
		if !strings.Contains(out, "wrote "+f+"\n") {
			t.Errorf("did not write %s:\n%s", f, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "CLAUDE.md")); err == nil {
		t.Fatal("fletch ax sync wrote CLAUDE.md")
	}

	os.RemoveAll(filepath.Join(dir, ".cursor"))
	if out, _, code = runCLI(t, "ax", "init"); code != 0 || !strings.Contains(out, "wrote .cursor/mcp.json") {
		t.Fatalf("ax init did not repeat the recorded agents: %d\n%s", code, out)
	}
	cfg, err := ax.LoadAXConfig(dir)
	if err != nil || !slices.Equal(cfg.Agents, ax.Agents) {
		t.Fatalf("ax.json: %+v %v", cfg, err)
	}

	files := map[string]string{}
	_ = filepath.WalkDir(filepath.Join(dir, ".claude"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(dir, p)
			files[filepath.ToSlash(rel)] = string(b)
		}
		return err
	})
	app, err := loadApp(t.Context(), os.Stderr)
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range ax.CheckDrift(files, &app.report) {
		t.Error(err)
	}
}

func TestAskAgents(t *testing.T) {
	var out strings.Builder
	for in, want := range map[string][]string{"\n": {"claude"}, "": {"claude"}, "cursor, codex\n": {"cursor", "codex"}} {
		got, err := askAgents(strings.NewReader(in), &out)
		if err != nil || !slices.Equal(got, want) {
			t.Errorf("askAgents(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := askAgents(strings.NewReader("vim\n"), &out); err == nil {
		t.Error("an unknown agent was accepted")
	}
	if !strings.Contains(out.String(), "Agents to set up (claude,cursor,codex,gemini,vscode,opencode) [claude]: ") {
		t.Errorf("prompt = %q", out.String())
	}
}
