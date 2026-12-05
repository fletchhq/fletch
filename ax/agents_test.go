package ax

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func write(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func missing(dir, rel string) bool {
	_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
	return os.IsNotExist(err)
}

func runSync(t *testing.T, dir string, agents []string) SyncResult {
	t.Helper()
	res, err := Sync(dir, SyncInput{Version: "0.1.0", Module: "example.com/app", Skills: testSkills, Agents: agents})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestParseAgents(t *testing.T) {
	got, err := ParseAgents(" Cursor, claude,,cursor,opencode ")
	if err != nil || !slices.Equal(got, []string{"claude", "cursor", "opencode"}) {
		t.Fatalf("ParseAgents = %v, %v", got, err)
	}
	if _, err := ParseAgents("claude,junie"); err == nil || !strings.Contains(err.Error(), `unknown agent "junie"`) {
		t.Fatalf("unknown agent: %v", err)
	}
}

func TestSyncAgentFanOut(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".cursor/mcp.json", `{"mcpServers":{"github":{"command":"gh-mcp"}},"other":1}`)
	write(t, dir, "opencode.json", `{"theme":"dark"}`)
	write(t, dir, ".codex/config.toml", "model = \"o5\"")
	write(t, dir, ".gemini/settings.json", `{"contextFileName":"GEMINI.md"}`)

	res := runSync(t, dir, Agents)
	if len(res.Warnings) != 0 {
		t.Fatalf("warnings: %v", res.Warnings)
	}
	if !missing(dir, "CLAUDE.md") {
		t.Fatal("Sync wrote CLAUDE.md")
	}
	var cfg AXConfig
	if json.Unmarshal([]byte(read(t, dir, AXConfigFile)), &cfg) != nil || !slices.Equal(cfg.Agents, Agents) {
		t.Fatalf("ax.json = %s", read(t, dir, AXConfigFile))
	}

	var cursor struct {
		MCPServers map[string]struct {
			Command string
			Args    []string
		}
		Other int
	}
	if err := json.Unmarshal([]byte(read(t, dir, ".cursor/mcp.json")), &cursor); err != nil || cursor.MCPServers["github"].Command != "gh-mcp" ||
		cursor.MCPServers["fletch"].Command != "fletch" || !slices.Equal(cursor.MCPServers["fletch"].Args, []string{"mcp"}) || cursor.Other != 1 {
		t.Fatalf(".cursor/mcp.json: %+v %v", cursor, err)
	}
	if rule := read(t, dir, ".cursor/rules/fletch.mdc"); !strings.HasPrefix(rule, "---\ndescription:") || !strings.Contains(rule, "alwaysApply: true") || !strings.Contains(rule, "AGENTS.md") {
		t.Fatalf("cursor rule:\n%s", rule)
	}
	codex := read(t, dir, ".codex/config.toml")
	if codex != "model = \"o5\"\n\n"+codexBegin+"\n[mcp_servers.fletch]\ncommand = \"fletch\"\nargs = [\"mcp\"]\n"+codexEnd+"\n" {
		t.Fatalf("codex:\n%s", codex)
	}
	var gemini map[string]any
	_ = json.Unmarshal([]byte(read(t, dir, ".gemini/settings.json")), &gemini)
	if gemini["contextFileName"] != "GEMINI.md" || gemini["mcpServers"].(map[string]any)["fletch"] == nil {
		t.Fatalf("gemini: %v", gemini)
	}
	if vs := read(t, dir, ".vscode/mcp.json"); !strings.Contains(vs, `"type": "stdio"`) || !strings.Contains(vs, `"servers"`) {
		t.Fatalf("vscode:\n%s", vs)
	}
	var oc map[string]any
	_ = json.Unmarshal([]byte(read(t, dir, "opencode.json")), &oc)
	if oc["theme"] != "dark" || oc["$schema"] == nil || fmt.Sprint(oc["mcp"].(map[string]any)["fletch"].(map[string]any)["command"]) != "[fletch mcp]" {
		t.Fatalf("opencode: %v", oc)
	}
	for _, p := range skillPaths() {
		name := strings.Split(p, "/")[2]
		mirror := read(t, dir, ".claude/skills/"+name+"/SKILL.md")
		if !strings.HasPrefix(mirror, "---\nname: "+name+"\n") || !strings.Contains(mirror, mirrorMarker+p) {
			t.Fatalf("claude mirror of %s:\n%.300s", name, mirror)
		}
	}

	// A plain sync repeats the recorded agents and changes nothing.
	before := readTree(t, dir)
	runSync(t, dir, nil)
	if after := readTree(t, dir); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatal("a second sync changed files")
	}

	// Dropping agents removes the files that are wholly Sync's.
	write(t, dir, ".claude/skills/mine/SKILL.md", "---\nname: mine\ndescription: x\n---\n")
	runSync(t, dir, []string{"cursor"})
	if !missing(dir, ".claude/skills/live-components/SKILL.md") || missing(dir, ".claude/skills/mine/SKILL.md") || missing(dir, ".cursor/rules/fletch.mdc") {
		t.Fatal("dropping claude: mirrors not pruned, or the user's skill was")
	}
	runSync(t, dir, []string{})
	if !missing(dir, ".cursor/rules/fletch.mdc") || read(t, dir, AXConfigFile) != "{\n  \"agents\": []\n}\n" {
		t.Fatalf("dropping cursor: %s", read(t, dir, AXConfigFile))
	}
}

func TestSyncLeavesUserAgentFilesAlone(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".codex/config.toml", "[mcp_servers.fletch]\ncommand = \"/opt/fletch\"\n")
	write(t, dir, ".vscode/mcp.json", "{\n  // comments make this JSONC\n  \"servers\": {}\n}\n")
	write(t, dir, ".cursor/rules/fletch.mdc", "my own rule\n")
	write(t, dir, ".claude/skills/live-components/SKILL.md", "---\nname: live-components\ndescription: mine\n---\n")
	res := runSync(t, dir, []string{"claude", "codex", "vscode", "cursor"})
	if len(res.Warnings) != 4 {
		t.Fatalf("warnings: %q", res.Warnings)
	}
	for rel, want := range map[string]string{
		".codex/config.toml":                      "[mcp_servers.fletch]\ncommand = \"/opt/fletch\"\n",
		".cursor/rules/fletch.mdc":                "my own rule\n",
		".claude/skills/live-components/SKILL.md": "---\nname: live-components\ndescription: mine\n---\n",
	} {
		if got := read(t, dir, rel); got != want {
			t.Errorf("%s was rewritten:\n%s", rel, got)
		}
	}
	if !strings.Contains(read(t, dir, ".vscode/mcp.json"), "// comments") {
		t.Error("JSONC file was rewritten")
	}
}

func TestSyncGuidelinesFitTheBudget(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".ai/guidelines/10-money.md", "Money is int64 cents.\nNever float64.")
	write(t, dir, ".ai/guidelines/20-big.md", strings.Repeat("A long guideline line.\n", 80))
	write(t, dir, ".ai/guidelines/30-small.md", "Small rule after the big one.")
	write(t, dir, ".ai/guidelines/notes.txt", "not a guideline")
	runSync(t, dir, nil)

	block, _ := AgentsBlock([]byte(read(t, dir, "AGENTS.md")))
	if n := strings.Count(block, "\n") + 1; n > MaxAgentsLines {
		t.Fatalf("block is %d lines", n)
	}
	if !strings.Contains(block, "### App guidelines\n\nMoney is int64 cents.\nNever float64.") || strings.Contains(block, "A long guideline") ||
		strings.Contains(block, "Small rule") || !strings.Contains(block, "More app guidelines: `.agents/skills/app-guidelines/SKILL.md`.") {
		t.Fatalf("block:\n%s", block)
	}
	skill := read(t, dir, ".agents/skills/app-guidelines/SKILL.md")
	if name, _, err := SkillFrontmatter(skill); err != nil || name != GuidelinesSkill || !strings.Contains(skill, "A long guideline") ||
		strings.Index(skill, "A long guideline") > strings.Index(skill, "Small rule") || strings.Contains(skill, "Money is") {
		t.Fatalf("overflow skill:\n%.400s", skill)
	}

	_ = os.Remove(filepath.Join(dir, ".ai", "guidelines", "20-big.md"))
	runSync(t, dir, nil)
	block, _ = AgentsBlock([]byte(read(t, dir, "AGENTS.md")))
	if !strings.Contains(block, "Small rule after the big one.") || strings.Contains(block, "More app guidelines") || !missing(dir, ".agents/skills/app-guidelines/SKILL.md") {
		t.Fatalf("after the big guideline went:\n%s", block)
	}
}

func TestSyncCopiesUserSkills(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, ".ai/skills/deploy-app/SKILL.md", "---\nname: deploy-app\ndescription: Use when deploying this app.\n---\n\nRun make deploy.\n")
	write(t, dir, ".ai/skills/billing/SKILL.md", "---\nname: billing\ndescription: Use for billing.\n---\n")
	write(t, dir, ".ai/skills/testing/SKILL.md", "---\nname: testing\ndescription: clashes with a topic\n---\n")
	write(t, dir, ".agents/skills/billing/SKILL.md", "hand-written, not a copy\n")
	res := runSync(t, dir, []string{"claude"})

	copied := read(t, dir, ".agents/skills/deploy-app/SKILL.md")
	if !strings.HasPrefix(copied, "---\nname: deploy-app\n") || !strings.Contains(copied, copiedMarker+".ai/skills/deploy-app/SKILL.md") || !strings.Contains(copied, "Run make deploy.") {
		t.Fatalf("copy:\n%s", copied)
	}
	if !strings.Contains(read(t, dir, ".claude/skills/deploy-app/SKILL.md"), "Run make deploy.") {
		t.Fatal("user skill not mirrored for claude")
	}
	if read(t, dir, ".agents/skills/billing/SKILL.md") != "hand-written, not a copy\n" || strings.Contains(read(t, dir, ".agents/skills/testing/SKILL.md"), "clashes") {
		t.Fatal("a user skill clobbered a file")
	}
	if len(res.Warnings) != 2 {
		t.Fatalf("warnings: %q", res.Warnings)
	}
	if block, _ := AgentsBlock([]byte(read(t, dir, "AGENTS.md"))); !strings.Contains(block, "- `.agents/skills/deploy-app/SKILL.md`: Use when deploying this app.") {
		t.Fatalf("block does not list the user skill:\n%s", block)
	}

	_ = os.RemoveAll(filepath.Join(dir, ".ai", "skills", "deploy-app"))
	runSync(t, dir, nil)
	if !missing(dir, ".agents/skills/deploy-app/SKILL.md") || !missing(dir, ".claude/skills/deploy-app/SKILL.md") {
		t.Fatal("copy of a removed user skill not pruned")
	}
}

func TestSyncPrunesUpgradeSkillsAndIndexesRules(t *testing.T) {
	dir := t.TempDir()
	name := UpgradeSkillName("0.2.0", "0.3.0")
	write(t, dir, ".agents/skills/"+name+"/SKILL.md", RenderUpgradeSkill("0.2.0", "0.3.0", "Run fletch check."))
	write(t, dir, ".agents/skills/upgrade-notes/SKILL.md", "---\nname: upgrade-notes\ndescription: mine\n---\n")
	if _, err := RecordRule(dir, Rule{Title: "Billing money", Body: "Cents.", Globs: []string{"modules/billing/**"}}); err != nil {
		t.Fatal(err)
	}
	res := runSync(t, dir, []string{"cursor"})
	if !missing(dir, ".agents/skills/"+name+"/SKILL.md") || !slices.Contains(res.Removed, ".agents/skills/"+name+"/SKILL.md") || missing(dir, ".agents/skills/upgrade-notes/SKILL.md") {
		t.Fatalf("upgrade skill pruning: removed %v", res.Removed)
	}
	block, _ := AgentsBlock([]byte(read(t, dir, "AGENTS.md")))
	if !strings.Contains(block, "Read `.ai/rules/index.md` (1 rules)") {
		t.Fatalf("block:\n%s", block)
	}
	if rule := read(t, dir, ".cursor/rules/fletch.mdc"); !strings.Contains(rule, "- `.ai/rules/billing-money.md`: Billing money (`modules/billing/**`)") {
		t.Fatalf("cursor rule:\n%s", rule)
	}
}

func TestRenderUpgradeSkill(t *testing.T) {
	src := RenderUpgradeSkill("v0.2.0", "0.3.0-dev", "1. Run fletch check.")
	name, desc, err := SkillFrontmatter(src)
	if err != nil || name != "upgrade-v0-2-0-to-0-3-0-dev" || !strings.Contains(desc, "from v0.2.0 to 0.3.0-dev") || !hasMarkerLine(src, upgradeMarker) {
		t.Fatalf("%q %q %v\n%s", name, desc, err, src)
	}
}

func TestWriteUpgradeSkillIsRemovedByTheNextSync(t *testing.T) {
	dir := t.TempDir()
	runSync(t, dir, []string{"claude"})
	wrote, err := WriteUpgradeSkill(dir, "0.2.0", "0.3.0", "## Steps\n\n1. Run fletch check.")
	name := UpgradeSkillName("0.2.0", "0.3.0")
	if err != nil || !slices.Equal(wrote, []string{".agents/skills/" + name + "/SKILL.md", ".claude/skills/" + name + "/SKILL.md"}) {
		t.Fatalf("wrote %v, %v", wrote, err)
	}
	if !strings.Contains(read(t, dir, ".claude/skills/"+name+"/SKILL.md"), "1. Run fletch check.") {
		t.Fatal("mirror lacks the body")
	}
	res := runSync(t, dir, nil)
	if !missing(dir, ".agents/skills/"+name+"/SKILL.md") || !missing(dir, ".claude/skills/"+name+"/SKILL.md") || len(res.Removed) != 2 {
		t.Fatalf("not pruned: %v", res.Removed)
	}
	write(t, dir, ".agents/skills/"+name+"/SKILL.md", "mine\n")
	if _, err := WriteUpgradeSkill(dir, "0.2.0", "0.3.0", "x"); err == nil || read(t, dir, ".agents/skills/"+name+"/SKILL.md") != "mine\n" {
		t.Fatal("overwrote a user file")
	}
}
