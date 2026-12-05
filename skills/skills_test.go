package skills_test

import (
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/skills"
)

var (
	mdLink    = regexp.MustCompile(`\]\(([^)#\s]+)(#[^)]*)?\)`)
	codeSpan  = regexp.MustCompile("`[^`]*`")
	topicLink = regexp.MustCompile(`^\.\./[a-z-]+/SKILL\.md$`)
)

func skillFiles(t *testing.T) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := fs.WalkDir(skills.FS, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(skills.FS, p)
		files[p] = string(b)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// TestEmbeddedSkillsStandAlone uses only the embedded tree, from a
// directory outside the repository, as the fletch binary does.
func TestEmbeddedSkillsStandAlone(t *testing.T) {
	t.Chdir(t.TempDir())
	topics, err := ax.LoadSkills(skills.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(topics) < 14 {
		t.Fatalf("%d topic skills", len(topics))
	}
	res, err := ax.Sync(".", ax.SyncInput{Version: "0.1.0", Skills: skills.FS})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Wrote) != len(topics)+2 {
		t.Errorf("wrote %v", res.Wrote)
	}
}

func TestSkillsAreWellFormed(t *testing.T) {
	files := skillFiles(t)
	topics, err := ax.LoadSkills(skills.FS)
	if err != nil {
		t.Fatal(err)
	}
	router := files["fletch/SKILL.md"]
	for p, text := range files {
		if path.Ext(p) == ".go" {
			continue
		}
		dir := path.Dir(p)
		if path.Base(p) != "SKILL.md" {
			t.Errorf("%s: only SKILL.md files belong in the tree", p)
			continue
		}
		name, desc, err := ax.SkillFrontmatter(text)
		if err != nil {
			t.Errorf("%s: %v", p, err)
			continue
		}
		if name != path.Base(dir) {
			t.Errorf("%s: name %q does not match its directory", p, name)
		}
		if !strings.HasPrefix(desc, "Use when ") || len(desc) > 200 {
			t.Errorf("%s: description should be a short read-when trigger: %q", p, desc)
		}
		limit := 120
		if p == "fletch/SKILL.md" {
			limit = 80
		}
		if n := strings.Count(text, "\n"); n > limit {
			t.Errorf("%s: %d lines, over %d", p, n, limit)
		}
		if !strings.Contains(text, "\nRead when ") || !strings.Contains(text, "\n## Done when\n\n- [ ] ") {
			t.Errorf("%s: needs a trigger line and a done-when list", p)
		}
		for _, m := range mdLink.FindAllStringSubmatch(codeSpan.ReplaceAllString(text, ""), -1) {
			target := m[1]
			if strings.Contains(target, "://") {
				continue
			}
			if _, ok := files[path.Join(dir, target)]; !ok {
				t.Errorf("%s: broken link %s", p, target)
			}
			if dir != "fletch" && !topicLink.MatchString(target) {
				t.Errorf("%s: a topic may link only to ../<topic>/SKILL.md, which works installed too: %s", p, target)
			}
		}
		for _, tool := range ax.ToolRefs(text) {
			if _, ok := ax.LookupTool(tool); !ok {
				t.Errorf("%s: names tool %q, which the registry does not have", p, tool)
			}
		}
	}
	for _, s := range topics {
		if !strings.Contains(router, "(topics/"+s.Name+"/SKILL.md)") {
			t.Errorf("fletch/SKILL.md does not route to %s", s.Name)
		}
	}
	// These topics ship with sight and aikit, whose skills fletch ax sync
	// installs from go.mod; a copy here would shadow them.
	for _, moved := range []string{"admin-dashboards", "ai", "mcp", "agents", "converse"} {
		if slices.ContainsFunc(topics, func(s ax.Skill) bool { return s.Name == moved }) {
			t.Errorf("topic %s belongs to an ecosystem module", moved)
		}
	}
}
