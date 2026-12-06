package runner

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestNewAgentTemplateBuildsAndTests(t *testing.T) {
	root := scaffoldRoot(t)
	dir := filepath.Join(t.TempDir(), "helper")
	out, errOut, code := runCLI(t, "new", "helper", "--dir", dir, "--module", "example.com/helper", "--fletch-path", root, "--template", "agent")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if !strings.Contains(out, "go mod tidy && fletch ax sync") {
		t.Errorf("fletch new --template agent does not say to run go mod tidy:\n%s", out)
	}
	tidyScaffold(t, dir)
	syncAIKitSkills(t, dir)
	for _, f := range []string{
		"modules/assistant/agent.go", "modules/assistant/tools.go", "modules/assistant/schema.go", "modules/assistant/bot.go",
		"modules/assistant/module.go", "modules/assistant/views/chat.crest", "modules/assistant/evals/assistant_eval_test.go",
		"config/ai.yaml", "config/ai.go", "database/migrations/20260101000001_create_assistant.sql", "AGENTS.md",
		"modules/home/module.go",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "CLAUDE.md")); err == nil {
		t.Error("the agent template must not write CLAUDE.md")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "modules/assistant/evals/assistant_eval_test.go")); !strings.HasPrefix(string(b), "//go:build eval\n") {
		t.Errorf("the eval test is not behind the eval tag:\n%s", b)
	}
	aiYAML, _ := os.ReadFile(filepath.Join(dir, "config/ai.yaml"))
	for _, want := range []string{`provider: ""`, `model: ""`, "enabled: false"} {
		if !strings.Contains(string(aiYAML), want) {
			t.Errorf("config/ai.yaml lacks %q:\n%s", want, aiYAML)
		}
	}
	if regexp.MustCompile(`enabled: true|gpt-|claude-|gemini-\d|price:`).Match(aiYAML) {
		t.Errorf("config/ai.yaml names a model, a price, or an enabled server:\n%s", aiYAML)
	}
	m, err := readScaffoldManifest(dir)
	if err != nil || m.Template != "agent" {
		t.Fatalf("manifest template = %q, %v", m.Template, err)
	}
	if _, ok := m.Files["modules/assistant/agent.go"]; !ok {
		t.Error("the manifest does not track modules/assistant/agent.go")
	}

	goIn(t, dir, "vet", "./...")
	goIn(t, dir, "vet", "-tags", "eval", "./modules/assistant/evals/")
	out = goIn(t, dir, "test", "-count=1", "./...")
	for _, want := range []string{"ok  \texample.com/helper/modules/assistant", "ok  \texample.com/helper/modules/home"} {
		if !strings.Contains(out, want) {
			t.Fatalf("scaffold tests did not run (%q):\n%s", want, out)
		}
	}

	t.Chdir(dir)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=readonly")
	genned := map[string]string{}
	for _, f := range []string{"modules/assistant/views/chat_crest.go", "modules/assistant/schema_gen.go"} {
		b, _ := os.ReadFile(f)
		genned[f] = string(b)
	}
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	for f, before := range genned {
		if after, _ := os.ReadFile(f); string(after) != before {
			t.Errorf("the scaffolded %s is not what fletch gen writes:\n%s", f, after)
		}
	}
	if out, errOut, code := runCLI(t, "db", "generate", "--dry-run", "--non-interactive"); code != 0 || !strings.Contains(out, "no schema changes") {
		t.Fatalf("the agent snapshot does not match its schema: exit %d %s %s", code, out, errOut)
	}
	if out, errOut, code := runCLI(t, "check", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("fletch check of the agent app: exit %d %s %s", code, out, errOut)
	}
}

func TestNewRejectsUnknownTemplate(t *testing.T) {
	_, errOut, code := runCLI(t, "new", "x", "--dir", t.TempDir(), "--template", "robot")
	if code != 2 || !strings.Contains(errOut, `--template "robot"`) {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestAgentGoModRequiresAIModules(t *testing.T) {
	mod, _, err := scaffoldGoModWith("example.com/demo", "", scaffoldVariant{template: "agent"})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range slices.Concat(scaffoldModules, scaffoldAgentModules) {
		if !strings.Contains(mod, "\t"+m+" v") {
			t.Errorf("go.mod does not require %s:\n%s", m, mod)
		}
	}
	base, _, _ := scaffoldGoMod("example.com/demo", "")
	if strings.Contains(base, "/ai") {
		t.Errorf("the web template requires an ai module:\n%s", base)
	}
}

func TestAgentPatchesApply(t *testing.T) {
	for _, single := range []bool{false, true} {
		files := scaffoldTemplatesWith(scaffoldVariant{single: single, template: "agent"})
		got := map[string]string{}
		for _, f := range files {
			got[f.path] = f.content
		}
		if !strings.Contains(got["config/config.go"], "AI       AIConfig       `yaml:\"ai\"`") {
			t.Errorf("single=%v: config.go lacks the AI section", single)
		}
		if !strings.Contains(got["bootstrap/app.go"], "app.Mount(notes, asst)") {
			t.Errorf("single=%v: bootstrap does not mount the assistant", single)
		}
		n := 0
		for _, f := range files {
			if f.path == "database/migrations/snapshot.json" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("single=%v: snapshot.json is written %d times", single, n)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"v0.49.0", "v0.50.0", -1},
		{"v1.10.0", "v1.9.9", 1},
		{"v1.2.3", "v1.2.3", 0},
		{"v1.2.3", "v1.2.3-rc.1", 1},
		{"v0.0.0-20240606120523-5a60cdf6a761", "v0.0.0-20230129092748-24d4a6f8daec", 1},
		{"v2.0.0+incompatible", "v1.9.0", 1},
	} {
		got := compareVersions(c.a, c.b)
		if (got > 0) != (c.want > 0) || (got < 0) != (c.want < 0) {
			t.Errorf("compareVersions(%s, %s) = %d, want sign %d", c.a, c.b, got, c.want)
		}
	}
}

func TestMergeModFilesKeepsHigherVersion(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "ai"), 0o755); err != nil {
		t.Fatal(err)
	}
	mod := "module x/ai\n\ngo 1.27\n\nrequire (\n\tgolang.org/x/sys v0.51.0\n\tgolang.org/x/text v0.1.0 // indirect\n)\n"
	if err := os.WriteFile(filepath.Join(root, "ai", "go.mod"), []byte(mod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ai", "go.sum"), []byte("a h1:x\nb h1:y\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	req, sum := mergeModFiles(root, []string{"ai"}, []string{"golang.org/x/sys v0.50.0", "golang.org/x/text v0.44.0 // indirect"}, []byte("a h1:x\n"))
	want := []string{"golang.org/x/sys v0.51.0", "golang.org/x/text v0.44.0 // indirect"}
	if !slices.Equal(req, want) {
		t.Errorf("requires = %q, want %q", req, want)
	}
	if string(sum) != "a h1:x\nb h1:y\n" {
		t.Errorf("sum = %q", sum)
	}
}
