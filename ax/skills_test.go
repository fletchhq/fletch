package ax

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// testSkills is the skills tree of this repository.
var testSkills = os.DirFS(filepath.Join("..", "skills"))

func writeFile(t *testing.T, dir, rel, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func statesOf(t *testing.T, dir string) map[string]SkillState {
	t.Helper()
	plan, err := PlanSkills(dir, testSkills)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]SkillState{}
	for _, st := range plan {
		out[st.Name] = st.State
	}
	return out
}

func TestSyncUpdatesManagedSkillsInPlace(t *testing.T) {
	dir := t.TempDir()
	if _, err := Sync(dir, SyncInput{Version: "0.1.0", Skills: testSkills}); err != nil {
		t.Fatal(err)
	}
	live := skillPath("live-components")
	current := readTree(t, dir)[live]
	older := strings.Replace(current, "## Rules\n", "## Rules\n\n- A rule an older Fletch shipped.\n", 1)
	writeFile(t, dir, live, older)
	legacy := "---\nname: auth-and-inputs\ndescription: \"Use when adding a route.\"\n---\n\n# Auth and inputs\n\n" + legacySkillLine + "\n"
	writeFile(t, dir, skillPath("auth-and-inputs"), legacy)
	writeFile(t, dir, skillPath("old-topic"), "---\nname: old-topic\ndescription: x\n---\n"+skillMarkerLine("old-topic")+"old\n")
	custom := "---\nname: my-custom-skill\ndescription: \"Use when deploying to our cluster.\"\n---\n\nOur own notes.\n"
	writeFile(t, dir, skillPath("my-custom-skill"), custom)
	writeFile(t, dir, SkillsDir+"/my-custom-skill/notes.md", "keep\n")
	owned := "---\nname: testing\ndescription: \"Use when testing our way.\"\n---\n\nThe team took this one over.\n"
	writeFile(t, dir, skillPath("testing"), owned)
	stray := "---\nname: copied\ndescription: x\n---\n" + skillMarkerLine("live-components") + "copy\n"
	writeFile(t, dir, skillPath("copied"), stray)

	got := statesOf(t, dir)
	for name, want := range map[string]SkillState{
		"live-components": SkillStale, "auth-and-inputs": SkillRetired, "old-topic": SkillRetired,
		"testing": SkillUserOwned, "modules": SkillCurrent,
	} {
		if got[name] != want {
			t.Errorf("before sync: %s is %q, want %q", name, got[name], want)
		}
	}
	for _, name := range []string{"my-custom-skill", "copied"} {
		if _, ok := got[name]; ok {
			t.Errorf("plan lists user skill %s", name)
		}
	}

	res, err := Sync(dir, SyncInput{Version: "0.2.0", Skills: testSkills})
	if err != nil {
		t.Fatal(err)
	}
	files := readTree(t, dir)
	if files[live] != current {
		t.Errorf("live-components was not rewritten in place:\n%s", files[live])
	}
	if !slices.Contains(res.Wrote, live) || slices.Contains(res.Wrote, skillPath("testing")) {
		t.Errorf("wrote %v", res.Wrote)
	}
	if want := []string{skillPath("auth-and-inputs"), skillPath("old-topic")}; !slices.Equal(res.Removed, want) {
		t.Errorf("removed %v, want %v", res.Removed, want)
	}
	for _, gone := range []string{"auth-and-inputs", "old-topic"} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(SkillsDir), gone)); !os.IsNotExist(err) {
			t.Errorf("retired skill %s still there: %v", gone, err)
		}
	}
	for rel, want := range map[string]string{
		skillPath("my-custom-skill"):            custom,
		SkillsDir + "/my-custom-skill/notes.md": "keep\n",
		skillPath("testing"):                    owned,
		skillPath("copied"):                     stray,
	} {
		if files[rel] != want {
			t.Errorf("%s changed:\n%q", rel, files[rel])
		}
	}
	if _, ok := files["CLAUDE.md"]; ok {
		t.Error("Sync wrote CLAUDE.md")
	}
	for name, st := range statesOf(t, dir) {
		if st != SkillCurrent && !(name == "testing" && st == SkillUserOwned) {
			t.Errorf("after sync: %s is %q", name, st)
		}
	}
}

func TestPlanSkillsIgnoresReportRegions(t *testing.T) {
	dir := t.TempDir()
	if _, err := Sync(dir, SyncInput{Version: "0.1.0", Report: sampleReport(), Skills: testSkills}); err != nil {
		t.Fatal(err)
	}
	if plugins := readTree(t, dir)[skillPath("crest-plugins")]; !strings.Contains(plugins, "- `<f:img>` (static_or_runtime)") {
		t.Fatalf("report not rendered:\n%s", plugins)
	}
	for name, st := range statesOf(t, dir) {
		if st != SkillCurrent {
			t.Errorf("%s is %q", name, st)
		}
	}
	p := filepath.Join(dir, filepath.FromSlash(skillPath("crest-plugins")))
	b, _ := os.ReadFile(p)
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), "## Rules", "## Rules (edited)", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := statesOf(t, dir)["crest-plugins"]; st != SkillStale {
		t.Errorf("edited crest-plugins is %q", st)
	}
}

func TestSyncWithoutSkillsTreeLeavesSkillsAlone(t *testing.T) {
	dir := t.TempDir()
	stale := "---\nname: old\ndescription: x\n---\n" + skillMarkerLine("old")
	writeFile(t, dir, skillPath("old"), stale)
	res, err := Sync(dir, SyncInput{Version: "0.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	files := readTree(t, dir)
	if files[skillPath("old")] != stale || len(res.Removed) > 0 || strings.Contains(files["AGENTS.md"], "### Skills") {
		t.Errorf("removed %v, AGENTS.md:\n%s", res.Removed, files["AGENTS.md"])
	}
}

func TestLoadSkillsRejectsBadTrees(t *testing.T) {
	for name, fsys := range map[string]fstest.MapFS{
		"no frontmatter": {SkillTopicsDir + "/a/SKILL.md": {Data: []byte("# A\n")}},
		"wrong name":     {SkillTopicsDir + "/a/SKILL.md": {Data: []byte("---\nname: b\ndescription: x\n---\n")}},
		"no description": {SkillTopicsDir + "/a/SKILL.md": {Data: []byte("---\nname: a\n---\n")}},
		"no topics":      {"fletch/SKILL.md": {Data: []byte("---\nname: fletch\ndescription: x\n---\n")}},
	} {
		if _, err := LoadSkills(fsys); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestSkillFrontmatterUnquotes(t *testing.T) {
	name, desc, err := SkillFrontmatter("---\r\nname: x\r\ndescription: \"Use when <f:img> says \\\"hi\\\".\"\r\n---\r\nbody\r\n")
	if err != nil || name != "x" || desc != `Use when <f:img> says "hi".` {
		t.Fatalf("%q %q %v", name, desc, err)
	}
}
