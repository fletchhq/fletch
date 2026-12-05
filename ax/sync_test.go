package ax

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncModularAppGetsCurrentGuidance(t *testing.T) {
	dir := t.TempDir()
	for _, f := range []string{"modules/billing/module.go", "modules/users/module.go", "bootstrap/app.go"} {
		p := filepath.Join(dir, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte("package x\n"), 0o644); err != nil {
			t.Fatalf("os.WriteFile: %v", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "modules", "notamodule"), 0o755); err != nil {
		t.Fatalf("os.MkdirAll: %v", err)
	}

	rep := sampleReport()
	rep.Config = &ConfigInspect{Env: "development", LoadedFiles: []string{"config/app.yaml"}}
	rep.Subsystems["storage"] = SubsystemInfo{Provider: "storage.disk", Default: "local", Disks: []DiskInspect{
		{Name: "local", Provider: "storage.disk"}, {Name: "s3", Provider: "storage.s3"},
	}}
	rep.Jobs = &JobsInspect{Kinds: []string{"billing.charge"}}
	rep.PubSub = &PubSubInspect{Topics: []string{"billing.paid"}}
	if _, err := Sync(dir, SyncInput{Version: "0.1.0", Report: rep, Skills: testSkills}); err != nil {
		t.Fatal(err)
	}
	files := readTree(t, dir)
	agents := files["AGENTS.md"]
	for _, want := range []string{
		"- Modules: `billing`, `users`\n",
		"- Config environment: `development` (1 files)\n",
		"- Storage disks: `local` (storage.disk, default), `s3` (storage.s3)\n",
		"- Job kinds: `billing.charge`\n",
		"- Pub/sub topics: `billing.paid`\n",
		"`fletch build [--json]`", "`fletch mod sync`", "`fletch make module|handler|live|job|command|policy|migration|seeder <name>`",
		"`fletch db generate <name>`", "`fletch config show|check|env-example`", "`fletch storage ls|stat|put|get|rm|sign",
		"`fletch jobs list|stats|retry|cancel|pause|resume`", "`fletch ax inspect [section] [--json]`",
	} {
		if !strings.Contains(agents, want) {
			t.Errorf("AGENTS.md lacks %q", want)
		}
	}
	for name, text := range files {
		if !strings.HasSuffix(name, ".md") {
			continue
		}
		for _, stale := range []string{"app/commands/", "db/schema.sql", "Atlas", "Bob", "fletch db diff", "db/models"} {
			if strings.Contains(text, stale) {
				t.Errorf("%s mentions %q", name, stale)
			}
		}
	}
	for _, skill := range []string{"modules", "config-and-credentials", "storage", "pubsub-and-events"} {
		if _, ok := files[".agents/skills/"+skill+"/SKILL.md"]; !ok {
			t.Errorf("no %s skill", skill)
		}
	}
	if testing := files[".agents/skills/testing/SKILL.md"]; !strings.Contains(testing, "tk.Nock") || !strings.Contains(testing, "quiver.EnqueueTx") {
		t.Errorf("testing skill:\n%s", testing)
	}
}

func TestSyncOlderLayoutKeepsItsGuidance(t *testing.T) {
	dir := t.TempDir()
	if _, err := Sync(dir, SyncInput{Version: "0.1.0"}); err != nil {
		t.Fatal(err)
	}
	agents := readTree(t, dir)["AGENTS.md"]
	if !strings.Contains(agents, "Older layout") || !strings.Contains(agents, "`fletch db diff <name>`") || strings.Contains(agents, "- Modules:") {
		t.Errorf("AGENTS.md:\n%s", agents)
	}
}
