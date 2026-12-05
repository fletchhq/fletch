package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func writeUnder(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, src := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func readUnder(t *testing.T, root, name string) (string, bool) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	return string(b), err == nil
}

const sightSkillMD = "---\nname: sight\ndescription: \"Use when building an admin panel with Sight.\"\n---\n\n# Sight\n\nDeclare resources with sight.NewResource.\n"

// ecosystemApp lays out an app whose go.mod resolves local copies of
// github.com/fletchhq/sight (one skill, skills/sight/SKILL.md) and
// github.com/fletchhq/aikit (topics under skills/aikit/topics) plus its
// aikit/mcp sub-module, which has neither docs nor skills. It returns the
// app directory, already the working directory.
func ecosystemApp(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	writeUnder(t, base, map[string]string{
		"sight/go.mod":                "module github.com/fletchhq/sight\n\ngo 1.27\n",
		"sight/sight.go":              "package sight\n",
		"sight/docs/sight.md":         "# Sight\n\nAdmin panels over Nock tables.\n",
		"sight/docs/plugins.md":       "# Sight plugins\n\n## Installers\n\nA plugin's Installer mounts its routes on the panel.\n",
		"sight/skills/sight/SKILL.md": sightSkillMD,

		"aikit/go.mod":                          "module github.com/fletchhq/aikit\n\ngo 1.27\n",
		"aikit/aikit.go":                        "package aikit\n",
		"aikit/docs/agents.md":                  "# Agents\n\nThread stores keep each conversation.\n",
		"aikit/skills/aikit/SKILL.md":           "---\nname: aikit\ndescription: \"Use when picking an aikit topic.\"\n---\n\nRouter.\n",
		"aikit/skills/aikit/topics/ai/SKILL.md": "---\nname: ai\ndescription: \"Use when calling a model with aikit.\"\n---\n\n# AI\n\nCall aikit.Generate.\n",
		"aikit/mcp/go.mod":                      "module github.com/fletchhq/aikit/mcp\n\ngo 1.27\n",
		"aikit/mcp/mcp.go":                      "package mcp\n",

		"app/go.mod": `module example.com/app

go 1.27

require (
	github.com/fletchhq/aikit v0.0.0
	github.com/fletchhq/aikit/mcp v0.0.0
	github.com/fletchhq/sight v0.0.0
)

replace (
	github.com/fletchhq/aikit => ../aikit
	github.com/fletchhq/aikit/mcp => ../aikit/mcp
	github.com/fletchhq/sight => ../sight
)
`,
		"app/app.go":                       "package app\n\nimport (\n\t_ \"github.com/fletchhq/aikit\"\n\t_ \"github.com/fletchhq/aikit/mcp\"\n\t_ \"github.com/fletchhq/sight\"\n)\n",
		"app/.agents/skills/mine/SKILL.md": "---\nname: mine\ndescription: \"Use when deploying our way.\"\n---\n\nOurs.\n",
	})
	app := filepath.Join(base, "app")
	t.Chdir(app)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	return app
}

func TestParseEcosystemModules(t *testing.T) {
	base := t.TempDir()
	writeUnder(t, base, map[string]string{
		"sight/docs/sight.md":         "# Sight\n",
		"tally/skills/tally/SKILL.md": sightSkillMD,
		"aikit-mcp/mcp.go":            "package mcp\n",
		"fletch/docs/quickstart.md":   "# Quickstart\n",
		"fletch/live/docs/x.md":       "# X\n",
		"other/docs/other.md":         "# Other\n",
		"sightapp/docs/app.md":        "# App\n",
	})
	dir := func(name string) string { return filepath.Join(base, name) }
	var out []byte
	for _, m := range []listedModule{
		{Path: "github.com/fletchhq/sightapp", Main: true, Dir: dir("sightapp")},
		{Path: "github.com/fletchhq/fletch", Version: "v0.2.0", Dir: dir("fletch")},
		{Path: "github.com/fletchhq/fletch/live", Version: "v0.2.0", Dir: dir("fletch/live")},
		{Path: "github.com/fletchhq/tally", Version: "v0.0.0", Dir: dir("tally"), Replace: &listedModule{Path: "../tally", Dir: dir("tally")}},
		{Path: "github.com/fletchhq/sight", Version: "v0.0.0-20261205121218-628d3b345a80", Dir: dir("sight")},
		{Path: "github.com/fletchhq/sight/v2", Version: "v2.0.0", Dir: dir("sight")},
		{Path: "github.com/fletchhq/aikit/mcp", Version: "v0.1.0", Dir: dir("aikit-mcp")},
		{Path: "github.com/fletchhq/domains", Version: "v0.1.0"},
		{Path: "example.com/other", Version: "v1.0.0", Dir: dir("other")},
	} {
		b, _ := json.MarshalIndent(m, "", "\t")
		out = append(out, b...)
		out = append(out, '\n')
	}
	got := parseEcosystemModules(out)
	var ids []string
	for _, s := range got {
		ids = append(ids, s.ID())
		if (s.Docs != nil) != (s.Module != "github.com/fletchhq/tally") || (s.Skills != nil) != (s.Module == "github.com/fletchhq/tally") {
			t.Errorf("%s: docs %v, skills %v", s.Module, s.Docs != nil, s.Skills != nil)
		}
	}
	if want := []string{"github.com/fletchhq/sight@v0.0.0-20261205121218-628d3b345a80", "github.com/fletchhq/tally"}; !slices.Equal(ids, want) {
		t.Errorf("sources %v, want %v", ids, want)
	}
}

func TestEcosystemSourcesOutsideAModule(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("GOWORK", "off")
	if sources, ok := ecosystemSources(t.Context()); !ok || len(sources) != 0 {
		t.Errorf("outside a module: %v, %v", sources, ok)
	}
}

// TestAXSyncDiscoversEcosystemModules runs fletch ax sync, docs, and check
// against an app that resolves sight and aikit, then upgrades sight and
// removes it from go.mod.
func TestAXSyncDiscoversEcosystemModules(t *testing.T) {
	app := ecosystemApp(t)
	ctx := t.Context()

	sources, ok := ecosystemSources(ctx)
	if !ok || len(sources) != 2 || sources[0].Module != "github.com/fletchhq/aikit" || sources[1].Module != "github.com/fletchhq/sight" || sources[0].Version != "" {
		t.Fatalf("sources %+v, ok %v", sources, ok)
	}

	if out, errOut, code := runCLI(t, "ax", "sync"); code != 0 {
		t.Fatalf("ax sync: exit %d %s %s", code, out, errOut)
	}
	sight, ok := readUnder(t, app, ".agents/skills/sight/SKILL.md")
	if !ok || !strings.Contains(sight, "<!-- fletch:managed skill=sight source=github.com/fletchhq/sight ") || !strings.Contains(sight, "sight.NewResource") {
		t.Fatalf("sight skill:\n%s", sight)
	}
	if ai, _ := readUnder(t, app, ".agents/skills/ai/SKILL.md"); !strings.Contains(ai, "source=github.com/fletchhq/aikit") {
		t.Errorf("ai skill:\n%s", ai)
	}
	if _, ok := readUnder(t, app, ".agents/skills/aikit/SKILL.md"); ok {
		t.Error("aikit's router skill was synced as a topic")
	}
	if _, ok := readUnder(t, app, ".agents/skills/live-components/SKILL.md"); !ok {
		t.Error("the core skills were not synced")
	}
	agents, _ := readUnder(t, app, "AGENTS.md")
	if !strings.Contains(agents, "`.agents/skills/sight/SKILL.md` (sight): Use when building an admin panel with Sight.") || !strings.Contains(agents, "`.agents/skills/ai/SKILL.md` (aikit):") {
		t.Errorf("AGENTS.md does not list the module skills:\n%s", agents)
	}
	if _, ok := readUnder(t, app, "CLAUDE.md"); ok {
		t.Error("ax sync wrote CLAUDE.md")
	}
	if diags := checkSkills(ctx, "."); len(diags) != 0 {
		t.Errorf("check after sync: %+v", diags)
	}

	out, errOut, code := runCLI(t, "docs", "list", "--json")
	var topics []docTopic
	if code != 0 || json.Unmarshal([]byte(out), &topics) != nil {
		t.Fatalf("docs list: exit %d %s %s", code, out, errOut)
	}
	var names []string
	for _, tp := range topics {
		names = append(names, tp.Topic)
	}
	for _, want := range []string{"quickstart", "nock", "sight/sight", "sight/plugins", "aikit/agents"} {
		if !slices.Contains(names, want) {
			t.Errorf("docs list lacks %s: %v", want, names)
		}
	}
	if out, _, code := runCLI(t, "docs", "show", "sight/plugins"); code != 0 || !strings.Contains(out, "Installer mounts its routes") {
		t.Errorf("docs show sight/plugins: exit %d\n%s", code, out)
	}
	if out, _, code := runCLI(t, "docs", "show", "quickstart"); code != 0 || out == "" {
		t.Errorf("docs show quickstart: exit %d", code)
	}
	for _, bad := range []string{"tally/stripe", "sight/../sight", "sight/"} {
		if _, errOut, code := runCLI(t, "docs", "show", bad); code != 1 || !strings.Contains(errOut, "unknown topic") {
			t.Errorf("docs show %s: exit %d %s", bad, code, errOut)
		}
	}
	out, errOut, code = runCLI(t, "docs", "search", "installer", "plugin", "routes", "--json")
	var hits []ax.DocHit
	if code != 0 || json.Unmarshal([]byte(out), &hits) != nil || len(hits) == 0 || !strings.HasPrefix(hits[0].ID, "sight/plugins") {
		t.Errorf("docs search: exit %d %s %s", code, out, errOut)
	}

	writeUnder(t, filepath.Dir(app), map[string]string{"sight/skills/sight/SKILL.md": strings.Replace(sightSkillMD, "sight.NewResource", "sight.Resource", 1)})
	if diags := checkSkills(ctx, "."); len(diags) != 1 || !strings.Contains(diags[0].Message, `"sight" is out of date with this app's github.com/fletchhq/sight`) {
		t.Errorf("check after a sight upgrade: %+v", diags)
	}
	rep := &upgradeReport{}
	planSkillUpgrade(ctx, rep)
	if !slices.Equal(rep.Regenerated, []string{".agents/skills/sight/SKILL.md"}) || len(rep.Removed) != 0 {
		t.Errorf("upgrade plan: regenerated %v, removed %v", rep.Regenerated, rep.Removed)
	}
	if _, _, code := runCLI(t, "ax", "sync"); code != 0 {
		t.Fatal("second ax sync failed")
	}
	if sight, _ := readUnder(t, app, ".agents/skills/sight/SKILL.md"); !strings.Contains(sight, "sight.Resource.") {
		t.Errorf("sight was not rewritten in place:\n%s", sight)
	}

	gomod, _ := readUnder(t, app, "go.mod")
	gomod = strings.Replace(gomod, "\tgithub.com/fletchhq/sight v0.0.0\n", "", 1)
	gomod = strings.Replace(gomod, "\tgithub.com/fletchhq/sight => ../sight\n", "", 1)
	writeUnder(t, app, map[string]string{"go.mod": gomod, "app.go": "package app\n\nimport _ \"github.com/fletchhq/aikit\"\n"})
	if diags := checkSkills(ctx, "."); len(diags) != 1 || !strings.Contains(diags[0].Message, "came from github.com/fletchhq/sight, which go.mod no longer resolves") {
		t.Errorf("check after removing sight: %+v", diags)
	}
	out, errOut, code = runCLI(t, "ax", "sync")
	if code != 0 || !strings.Contains(out, "removed .agents/skills/sight/SKILL.md") {
		t.Fatalf("ax sync after removing sight: exit %d %s %s", code, out, errOut)
	}
	if _, ok := readUnder(t, app, ".agents/skills/sight/SKILL.md"); ok {
		t.Error("sight's skill outlived its module")
	}
	if mine, _ := readUnder(t, app, ".agents/skills/mine/SKILL.md"); !strings.Contains(mine, "Ours.") {
		t.Error("the user's skill changed")
	}
	if _, _, code := runCLI(t, "docs", "show", "sight/plugins"); code != 1 {
		t.Error("docs still show a removed module")
	}
	if out, _, _ := runCLI(t, "docs", "search", "installer", "--json"); strings.Contains(out, "sight/") {
		t.Errorf("the docs index still has sight:\n%s", out)
	}
}

// TestMakeSightAliases: sight, admin, and sight-page name the Sight
// generators, so outside an app they fail for want of go.mod, not as
// unknown kinds.
func TestMakeSightAliases(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, kind := range []string{"sight", "admin", "sight-page"} {
		out, _, code := runCLI(t, "make", kind, "product", "--json")
		if code != 1 || !strings.Contains(out, `"no_app"`) {
			t.Errorf("make %s: exit %d %s", kind, code, out)
		}
	}
}
