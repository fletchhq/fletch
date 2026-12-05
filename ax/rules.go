package ax

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const (
	// RulesDir holds the project rules record_rule writes, under the app
	// root.
	RulesDir = ".ai/rules"
	// RulesIndexFile lists every rule in RulesDir.
	RulesIndexFile = RulesDir + "/index.md"

	maxSlug = 64
)

// Rule is one project rule: guidance for the files its globs match.
type Rule struct {
	Title string `json:"title"`
	// Body is the rule itself, in Markdown.
	Body        string   `json:"rule"`
	Globs       []string `json:"globs,omitempty"`
	Description string   `json:"description,omitempty"`
}

// RuleEntry is one rule of the index.
type RuleEntry struct {
	Slug        string   `json:"slug"`
	Path        string   `json:"path"`
	Title       string   `json:"title"`
	Description string   `json:"description,omitempty"`
	Globs       []string `json:"globs"`
}

// RecordResult is what RecordRule wrote.
type RecordResult struct {
	Path    string      `json:"path"`
	Created bool        `json:"created"`
	Index   string      `json:"index"`
	Rules   []RuleEntry `json:"rules"`
}

// Slug turns a title into a rule file name: lowercase ASCII letters,
// digits, and single dashes, at most 64 bytes. It never contains a path
// separator or a dot, so it cannot leave RulesDir.
func Slug(title string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(title) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= maxSlug {
			break
		}
	}
	return strings.Trim(b.String(), "-")
}

// RecordRule writes rule to dir/.ai/rules/<slug>.md, replacing a rule of
// the same slug, and rewrites the index.
func RecordRule(dir string, rule Rule) (RecordResult, error) {
	rule.Title = strings.TrimSpace(rule.Title)
	rule.Body = strings.TrimSpace(rule.Body)
	switch {
	case rule.Title == "" || rule.Body == "":
		return RecordResult{}, errors.New("a rule needs a title and a rule")
	case strings.ContainsAny(rule.Title, "\r\n"):
		return RecordResult{}, errors.New("the title must be one line")
	case strings.ContainsAny(rule.Description, "\r\n"):
		return RecordResult{}, errors.New("the description must be one line")
	}
	for _, g := range rule.Globs {
		if strings.TrimSpace(g) == "" || strings.ContainsAny(g, "\r\n") {
			return RecordResult{}, fmt.Errorf("glob %q must be one non-empty line", g)
		}
		if filepath.IsAbs(g) || strings.HasPrefix(g, "/") || slices.Contains(strings.Split(filepath.ToSlash(g), "/"), "..") {
			return RecordResult{}, fmt.Errorf("glob %q must be relative to the app root", g)
		}
	}
	slug := Slug(rule.Title)
	if slug == "" || slug == "index" {
		return RecordResult{}, fmt.Errorf("the title %q gives no usable file name", rule.Title)
	}
	rulesDir := filepath.Join(dir, filepath.FromSlash(RulesDir))
	p := filepath.Join(rulesDir, slug+".md")
	if filepath.Dir(p) != filepath.Clean(rulesDir) {
		return RecordResult{}, fmt.Errorf("rule path %s leaves %s", p, RulesDir)
	}
	_, statErr := os.Lstat(p)
	if err := os.MkdirAll(rulesDir, 0o755); err != nil {
		return RecordResult{}, err
	}
	if err := os.WriteFile(p, []byte(renderRule(rule)), 0o644); err != nil {
		return RecordResult{}, err
	}
	rules, err := WriteRuleIndex(dir)
	if err != nil {
		return RecordResult{}, err
	}
	return RecordResult{Path: RulesDir + "/" + slug + ".md", Created: errors.Is(statErr, fs.ErrNotExist), Index: RulesIndexFile, Rules: rules}, nil
}

func renderRule(r Rule) string {
	var b strings.Builder
	b.WriteString("---\n")
	desc := r.Description
	if desc == "" {
		desc = r.Title
	}
	fmt.Fprintf(&b, "description: %s\n", yamlString(desc))
	globs := make([]string, len(r.Globs))
	for i, g := range r.Globs {
		globs[i] = yamlString(g)
	}
	fmt.Fprintf(&b, "globs: [%s]\n", strings.Join(globs, ", "))
	b.WriteString("---\n\n")
	fmt.Fprintf(&b, "# %s\n\n%s\n", r.Title, r.Body)
	return b.String()
}

// yamlString quotes s as a YAML double-quoted scalar, which JSON string
// syntax is.
func yamlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// LoadRules reads the rules under dir/.ai/rules, sorted by slug; files
// that do not parse are listed with what could be read.
func LoadRules(dir string) ([]RuleEntry, error) {
	entries, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(RulesDir)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []RuleEntry
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, ".md") || name == "index.md" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(RulesDir), name))
		if err != nil {
			return nil, err
		}
		slug := strings.TrimSuffix(name, ".md")
		out = append(out, parseRule(slug, string(b)))
	}
	return out, nil
}

func parseRule(slug, md string) RuleEntry {
	r := RuleEntry{Slug: slug, Path: RulesDir + "/" + slug + ".md", Title: slug, Globs: []string{}}
	md = strings.ReplaceAll(md, "\r\n", "\n")
	body := md
	if rest, ok := strings.CutPrefix(md, "---\n"); ok {
		if front, after, ok := strings.Cut(rest, "\n---\n"); ok {
			body = after
			for line := range strings.Lines(front) {
				key, val, _ := strings.Cut(strings.TrimSpace(line), ":")
				val = strings.TrimSpace(val)
				switch key {
				case "description":
					r.Description = yamlScalar(val)
				case "globs":
					r.Globs = yamlList(val)
				}
			}
		}
	}
	for line := range strings.Lines(body) {
		if t, ok := strings.CutPrefix(strings.TrimSpace(line), "# "); ok {
			r.Title = t
			break
		}
	}
	return r
}

func yamlScalar(v string) string {
	var s string
	if strings.HasPrefix(v, `"`) && json.Unmarshal([]byte(v), &s) == nil {
		return s
	}
	return strings.Trim(v, `'`)
}

// yamlList reads a flow sequence ([a, "b"]) or a comma-separated scalar,
// the two forms editors write globs in.
func yamlList(v string) []string {
	out := []string{}
	var list []string
	if strings.HasPrefix(v, "[") && json.Unmarshal([]byte(v), &list) == nil {
		return append(out, list...)
	}
	for part := range strings.SplitSeq(strings.Trim(v, "[]"), ",") {
		if p := yamlScalar(strings.TrimSpace(part)); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// WriteRuleIndex rewrites dir/.ai/rules/index.md from the rules there. With
// no rules it removes the index.
func WriteRuleIndex(dir string) ([]RuleEntry, error) {
	rules, err := LoadRules(dir)
	if err != nil {
		return nil, err
	}
	p := filepath.Join(dir, filepath.FromSlash(RulesIndexFile))
	if len(rules) == 0 {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		return []RuleEntry{}, nil
	}
	var b strings.Builder
	b.WriteString("# Project rules\n\n")
	b.WriteString("Generated by `fletch ax sync` and the record_rule tool; edit the rule files, not this index. Read a rule before changing files its globs match.\n\n")
	b.WriteString("| Rule | Applies to | Description |\n| --- | --- | --- |\n")
	for _, r := range rules {
		globs := "all files"
		if len(r.Globs) > 0 {
			globs = "`" + strings.Join(r.Globs, "`, `") + "`"
		}
		fmt.Fprintf(&b, "| [%s](%s.md) | %s | %s |\n", cell(r.Title), r.Slug, cell(globs), cell(r.Description))
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o644); err != nil {
		return nil, err
	}
	return rules, nil
}

func cell(s string) string { return strings.ReplaceAll(s, "|", `\|`) }
