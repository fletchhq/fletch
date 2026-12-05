package ax

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSlug(t *testing.T) {
	for in, want := range map[string]string{
		"Use Nock, not raw SQL":       "use-nock-not-raw-sql",
		"../../etc/passwd":            "etc-passwd",
		"  Billing: money is int64! ": "billing-money-is-int64",
		"日本語":                         "",
		strings.Repeat("ab", 50):      strings.Repeat("ab", 32),
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRecordRule(t *testing.T) {
	dir := t.TempDir()
	res, err := RecordRule(dir, Rule{Title: "Money is int64 cents", Body: "Never use float64 for money.", Globs: []string{"modules/billing/**/*.go", `odd "quoted".go`}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != ".ai/rules/money-is-int64-cents.md" || !res.Created || len(res.Rules) != 1 {
		t.Fatalf("result = %+v", res)
	}
	b, _ := os.ReadFile(filepath.Join(dir, ".ai", "rules", "money-is-int64-cents.md"))
	want := "---\ndescription: \"Money is int64 cents\"\nglobs: [\"modules/billing/**/*.go\", \"odd \\\"quoted\\\".go\"]\n---\n\n# Money is int64 cents\n\nNever use float64 for money.\n"
	if string(b) != want {
		t.Fatalf("rule file:\n%s\nwant:\n%s", b, want)
	}

	if _, err := RecordRule(dir, Rule{Title: "Live views", Body: "Key every list.", Description: "Live | Crest"}); err != nil {
		t.Fatal(err)
	}
	res, err = RecordRule(dir, Rule{Title: "Money is INT64 cents!", Body: "Cents only.", Globs: []string{"modules/billing/**"}})
	if err != nil || res.Created {
		t.Fatalf("update: %+v %v", res, err)
	}
	index, _ := os.ReadFile(filepath.Join(dir, ".ai", "rules", "index.md"))
	for _, line := range []string{
		"| [Live views](live-views.md) | all files | Live \\| Crest |",
		"| [Money is INT64 cents!](money-is-int64-cents.md) | `modules/billing/**` | Money is INT64 cents! |",
	} {
		if !strings.Contains(string(index), line) {
			t.Errorf("index lacks %q:\n%s", line, index)
		}
	}
	rules, _ := LoadRules(dir)
	if len(rules) != 2 || !slices.Equal(rules[1].Globs, []string{"modules/billing/**"}) {
		t.Fatalf("rules = %+v", rules)
	}
}

func TestRecordRuleRejects(t *testing.T) {
	dir := t.TempDir()
	for name, r := range map[string]Rule{
		"no body":        {Title: "x"},
		"no title":       {Body: "x"},
		"multiline":      {Title: "a\nb", Body: "x"},
		"only symbols":   {Title: "../..", Body: "x"},
		"index":          {Title: "Index", Body: "x"},
		"absolute glob":  {Title: "x", Body: "x", Globs: []string{"/etc/*"}},
		"parent glob":    {Title: "x", Body: "x", Globs: []string{"modules/../../x"}},
		"newline glob":   {Title: "x", Body: "x", Globs: []string{"a\nb"}},
		"multiline desc": {Title: "x", Body: "x", Description: "a\nb"},
	} {
		if _, err := RecordRule(dir, r); err == nil {
			t.Errorf("%s: recorded", name)
		}
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("a rejected rule wrote files: %v", entries)
	}
}

func TestLoadRulesReadsHandWrittenRules(t *testing.T) {
	dir := t.TempDir()
	rules := filepath.Join(dir, ".ai", "rules")
	_ = os.MkdirAll(rules, 0o755)
	_ = os.WriteFile(filepath.Join(rules, "cursor-style.md"), []byte("---\r\ndescription: 'Cursor style'\r\nglobs: src/**/*.ts, \"lib/*.go\"\r\n---\r\n# Cursor style\r\n"), 0o644)
	_ = os.WriteFile(filepath.Join(rules, "plain.md"), []byte("No frontmatter.\n"), 0o644)
	got, err := LoadRules(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Title != "Cursor style" || got[0].Description != "Cursor style" || !slices.Equal(got[0].Globs, []string{"src/**/*.ts", "lib/*.go"}) || got[1].Title != "plain" {
		t.Fatalf("rules = %+v", got)
	}
}
