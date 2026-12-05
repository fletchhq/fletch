package ax

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

func skillMD(name, desc, body string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte("---\nname: " + name + "\ndescription: \"" + desc + "\"\n---\n\n" + body + "\n")}
}

// sightSource is a single-skill module: skills/sight/SKILL.md.
func sightSource(version, body string) Source {
	return Source{
		Module: "github.com/fletchhq/sight", Version: version,
		Skills: fstest.MapFS{"sight/SKILL.md": skillMD("sight", "Use when building an admin panel.", body)},
		Docs: fstest.MapFS{
			"sight.md":   {Data: []byte("# Sight\n\nPanels over Nock tables.\n")},
			"plugins.md": {Data: []byte("# Sight plugins\n\n## Installers\n\nA plugin installs its routes with an Installer.\n")},
		},
	}
}

// aikitSource is a multi-topic module: skills/aikit/topics/<name>/SKILL.md,
// with a router SKILL.md that is not a topic.
func aikitSource(version string) Source {
	return Source{
		Module: "github.com/fletchhq/aikit", Version: version,
		Skills: fstest.MapFS{
			"aikit/SKILL.md":               skillMD("aikit", "Use when choosing an aikit topic.", "Router."),
			"aikit/topics/ai/SKILL.md":     skillMD("ai", "Use when calling a model.", "# AI\n\nCall models with aikit.Generate."),
			"aikit/topics/agents/SKILL.md": skillMD("agents", "Use when building an agent.", "# Agents"),
		},
		Docs: fstest.MapFS{"agents.md": {Data: []byte("# Agents\n\nThread stores keep conversations.\n")}},
	}
}

func TestLoadModuleSkillsReadsBothLayouts(t *testing.T) {
	for _, c := range []struct {
		src  Source
		want []string
	}{
		{sightSource("v1", "x"), []string{"sight"}},
		{aikitSource("v1"), []string{"agents", "ai"}},
	} {
		got, err := LoadModuleSkills(c.src.Skills)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, s := range got {
			names = append(names, s.Name)
		}
		if !slices.Equal(names, c.want) {
			t.Errorf("%s: skills %v, want %v", c.src.Module, names, c.want)
		}
	}
	for name, fsys := range map[string]fstest.MapFS{
		"wrong name": {"sight/SKILL.md": skillMD("other", "x", "")},
		"duplicate":  {"a/topics/x/SKILL.md": skillMD("x", "x", ""), "x/SKILL.md": skillMD("x", "x", "")},
	} {
		if _, err := LoadModuleSkills(fsys); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestDocPrefix(t *testing.T) {
	for mod, want := range map[string]string{
		"github.com/fletchhq/sight":    "sight",
		"github.com/fletchhq/tally/v2": "tally",
		"example.com/flags":            "flags",
	} {
		if got := (Source{Module: mod}).DocPrefix(); got != want {
			t.Errorf("DocPrefix(%s) = %q, want %q", mod, got, want)
		}
	}
}

// TestSyncSourcesLifecycle installs a module's skill, upgrades it in place,
// and prunes it when the module leaves go.mod, while user skills stay.
func TestSyncSourcesLifecycle(t *testing.T) {
	dir := t.TempDir()
	custom := "---\nname: my-deploy\ndescription: \"Use when deploying.\"\n---\n\nOurs.\n"
	writeFile(t, dir, skillPath("my-deploy"), custom)
	sync := func(sources ...Source) SyncResult {
		t.Helper()
		res, err := Sync(dir, SyncInput{Version: "0.3.0", Skills: testSkills, Docs: testDocs, Sources: sources})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	sync(sightSource("v0.1.0", "# Sight\n\nOld text."), aikitSource("v0.1.0"))
	files := readTree(t, dir)
	sight := files[skillPath("sight")]
	if !strings.Contains(sight, "<!-- fletch:managed skill=sight source=github.com/fletchhq/sight@v0.1.0 ") || !strings.Contains(sight, "Old text.") {
		t.Fatalf("sight skill:\n%s", sight)
	}
	if !IsManagedSkill("sight", sight) || ManagedSkillSource(sight) != "github.com/fletchhq/sight" {
		t.Errorf("the new marker is not recognized: %q", ManagedSkillSource(sight))
	}
	if _, ok := files[skillPath("aikit")]; ok {
		t.Error("aikit's router SKILL.md was written as a topic skill")
	}
	if !strings.Contains(files[skillPath("ai")], "source=github.com/fletchhq/aikit@v0.1.0") {
		t.Errorf("ai skill:\n%s", files[skillPath("ai")])
	}
	if live := files[skillPath("live-components")]; !strings.Contains(live, "skill=live-components source=github.com/fletchhq/fletch (") {
		t.Errorf("core marker:\n%.300s", live)
	}
	agents := files["AGENTS.md"]
	for _, want := range []string{"`" + skillPath("sight") + "` (sight): Use when building an admin panel.", "`" + skillPath("agents") + "` (aikit):", "`" + skillPath("live-components") + "`: "} {
		if !strings.Contains(agents, want) {
			t.Errorf("AGENTS.md lacks %q:\n%s", want, agents)
		}
	}
	if _, ok := files["CLAUDE.md"]; ok {
		t.Error("Sync wrote CLAUDE.md")
	}
	ix, err := LoadDocIndex([]byte(files[DocsIndexFile]))
	if err != nil {
		t.Fatal(err)
	}
	if hits := ix.Search("installer routes plugin", 1); len(hits) == 0 || hits[0].ID != "sight/plugins#installers" || hits[0].Path != "sight/plugins.md" {
		t.Errorf("search hits %+v", hits)
	}
	if hits := ix.Search("keyed lists", 1); len(hits) == 0 || strings.Contains(hits[0].ID, "/") {
		t.Errorf("core docs lost their unprefixed ids: %+v", hits)
	}
	if !slices.Equal(ix.Modules, []string{"github.com/fletchhq/sight@v0.1.0", "github.com/fletchhq/aikit@v0.1.0"}) {
		t.Errorf("index modules %v", ix.Modules)
	}

	plan, err := PlanSkillSet(dir, mustSet(t, sightSource("v0.2.0", "# Sight\n\nNew text."), aikitSource("v0.2.0")))
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]SkillState{}
	for _, st := range plan {
		states[st.Name] = st.State
	}
	if states["sight"] != SkillStale || states["ai"] != SkillCurrent {
		t.Errorf("after a module upgrade: %v", states)
	}

	res := sync(sightSource("v0.2.0", "# Sight\n\nNew text."), aikitSource("v0.2.0"))
	if sight := readTree(t, dir)[skillPath("sight")]; !strings.Contains(sight, "New text.") || !strings.Contains(sight, "@v0.2.0") {
		t.Errorf("sight was not upgraded in place:\n%s", sight)
	}
	if len(res.Removed) != 0 {
		t.Errorf("an upgrade removed %v", res.Removed)
	}

	res = sync(aikitSource("v0.2.0"))
	if !slices.Equal(res.Removed, []string{skillPath("sight")}) {
		t.Errorf("removing sight from go.mod removed %v", res.Removed)
	}
	files = readTree(t, dir)
	if _, ok := files[skillPath("sight")]; ok {
		t.Error("sight's skill outlived its module")
	}
	if strings.Contains(files["AGENTS.md"], skillPath("sight")) {
		t.Error("AGENTS.md still lists sight")
	}
	if files[skillPath("my-deploy")] != custom {
		t.Error("the user's skill changed")
	}
}

func mustSet(t *testing.T, sources ...Source) SkillSet {
	t.Helper()
	set, err := LoadSkillSet(testSkills, sources)
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// TestSyncSourcesLeavesUserSkillsAlone: a user file or a symlink under a
// module skill's name is never written, and a module skill whose name a
// Fletch skill has is left out with a warning.
func TestSyncSourcesLeavesUserSkillsAlone(t *testing.T) {
	dir := t.TempDir()
	mine := "---\nname: sight\ndescription: \"Use when using our admin.\"\n---\n\nOur take.\n"
	writeFile(t, dir, skillPath("sight"), mine)
	target := filepath.Join(t.TempDir(), "SKILL.md")
	if err := os.WriteFile(target, []byte("linked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(SkillsDir), "ai"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(skillPath("ai")))); err != nil {
		t.Fatal(err)
	}
	clash := Source{Module: "github.com/fletchhq/tally", Version: "v1", Skills: fstest.MapFS{"testing/SKILL.md": skillMD("testing", "x", "theirs")}}
	res, err := Sync(dir, SyncInput{Version: "0.3.0", Skills: testSkills, Sources: []Source{sightSource("v1", "x"), aikitSource("v1"), clash}})
	if err != nil {
		t.Fatal(err)
	}
	files := readTree(t, dir)
	if files[skillPath("sight")] != mine {
		t.Errorf("Sync wrote over the user's sight skill:\n%s", files[skillPath("sight")])
	}
	if b, _ := os.ReadFile(target); string(b) != "linked\n" {
		t.Errorf("Sync wrote through a symlink: %q", b)
	}
	if strings.Contains(files[skillPath("testing")], "theirs") || !slices.ContainsFunc(res.Warnings, func(w string) bool {
		return strings.Contains(w, `skill "testing" of github.com/fletchhq/tally@v1`)
	}) {
		t.Errorf("a module took a Fletch skill's name; warnings %v", res.Warnings)
	}
}

// TestSyncPartialSourcesKeepsModuleSkills: when the modules cannot be
// listed, module skills stay and Fletch's retired skills still go.
func TestSyncPartialSourcesKeepsModuleSkills(t *testing.T) {
	dir := t.TempDir()
	if _, err := Sync(dir, SyncInput{Version: "0.3.0", Skills: testSkills, Sources: []Source{sightSource("v1", "x")}}); err != nil {
		t.Fatal(err)
	}
	gone := "---\nname: gone\ndescription: x\n---\n" + skillMarkerLineFor(Skill{Name: "gone", Module: CoreModule}) + "old\n"
	writeFile(t, dir, skillPath("gone"), gone)
	res, err := Sync(dir, SyncInput{Version: "0.3.0", Skills: testSkills, SourcesPartial: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Removed, []string{skillPath("gone")}) {
		t.Errorf("removed %v", res.Removed)
	}
	if _, ok := readTree(t, dir)[skillPath("sight")]; !ok {
		t.Error("a failed module listing pruned sight's skill")
	}
}

// TestSyncMovesOldCoreSkillsToTheirModule: an app synced before the split
// has Fletch-managed ai and admin-dashboards skills with the old marker.
// With aikit installed, ai is rewritten from aikit; admin-dashboards, which
// no module ships, is pruned.
func TestSyncMovesOldCoreSkillsToTheirModule(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"ai", "admin-dashboards"} {
		writeFile(t, dir, skillPath(name), "---\nname: "+name+"\ndescription: x\n---\n"+skillMarkerLine(name)+"from fletch/ai\n")
	}
	res, err := Sync(dir, SyncInput{Version: "0.3.0", Skills: testSkills, Sources: []Source{aikitSource("v1")}})
	if err != nil {
		t.Fatal(err)
	}
	if ai := readTree(t, dir)[skillPath("ai")]; !strings.Contains(ai, "Call models with aikit.Generate.") || !strings.Contains(ai, "source=github.com/fletchhq/aikit@v1") {
		t.Errorf("ai skill:\n%s", ai)
	}
	if !slices.Equal(res.Removed, []string{skillPath("admin-dashboards")}) {
		t.Errorf("removed %v", res.Removed)
	}
}
