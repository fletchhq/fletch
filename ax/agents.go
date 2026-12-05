package ax

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// Agents are the coding agents `fletch ax sync --agents` writes files for.
// Every agent reads AGENTS.md; Sync never writes a CLAUDE.md.
var Agents = []string{"claude", "cursor", "codex", "gemini", "vscode", "opencode"}

const (
	// AXConfigFile records the agents chosen with --agents, so a plain sync
	// repeats them.
	AXConfigFile = ".fletch/ax.json"
	// GuidelinesDir holds the app's own guidelines, merged into AGENTS.md
	// by file name.
	GuidelinesDir = ".ai/guidelines"
	// UserSkillsDir holds the app's own skills, copied to every agent.
	UserSkillsDir = ".ai/skills"
	// GuidelinesSkill takes the guidelines that do not fit in AGENTS.md.
	GuidelinesSkill = "app-guidelines"

	claudeSkillsDir = ".claude/skills"
	cursorRuleFile  = ".cursor/rules/fletch.mdc"
	codexConfig     = ".codex/config.toml"

	generatedMarker = "<!-- fletch:generated skill="
	copiedMarker    = "<!-- fletch:copied from="
	mirrorMarker    = "<!-- fletch:mirror of "
	upgradeMarker   = "<!-- fletch:upgrade-skill "
	cursorMarker    = "<!-- fletch:managed cursor rule (fletch ax sync rewrites this file; delete this line to keep your own edits) -->"
	codexBegin      = "# fletch:begin (fletch ax sync writes this block)"
	codexEnd        = "# fletch:end"
)

// AXConfig is the content of AXConfigFile.
type AXConfig struct {
	Agents []string `json:"agents"`
}

// ParseAgents reads a comma-separated agent list, such as "claude,cursor".
func ParseAgents(list string) ([]string, error) {
	out := []string{}
	for a := range strings.SplitSeq(list, ",") {
		a = strings.ToLower(strings.TrimSpace(a))
		switch {
		case a == "":
		case !slices.Contains(Agents, a):
			return nil, fmt.Errorf("unknown agent %q; choose from %s", a, strings.Join(Agents, ", "))
		case !slices.Contains(out, a):
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(x, y string) int { return slices.Index(Agents, x) - slices.Index(Agents, y) })
	return out, nil
}

// LoadAXConfig reads dir/.fletch/ax.json; a missing file is no agents.
func LoadAXConfig(dir string) (AXConfig, error) {
	var c AXConfig
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(AXConfigFile)))
	if errors.Is(err, fs.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("ax: %s: %w", AXConfigFile, err)
	}
	c.Agents, err = ParseAgents(strings.Join(c.Agents, ","))
	return c, err
}

// Guideline is one file of .ai/guidelines.
type Guideline struct {
	Name string
	Text string
}

// LoadGuidelines reads dir/.ai/guidelines/*.md in file-name order.
func LoadGuidelines(dir string) ([]Guideline, error) {
	entries, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(GuidelinesDir)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Guideline
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(GuidelinesDir), e.Name()))
		if err != nil {
			return nil, err
		}
		text := strings.TrimSpace(strings.ReplaceAll(string(b), "\r\n", "\n"))
		if text != "" {
			out = append(out, Guideline{Name: e.Name(), Text: text})
		}
	}
	return out, nil
}

// fitGuidelines splits guidelines into those that fit in room lines,
// whole files in order, and the rest.
func fitGuidelines(gs []Guideline, room int) (fit, overflow []Guideline) {
	used := 0
	for i, g := range gs {
		n := strings.Count(g.Text, "\n") + 2
		if used+n > room {
			return gs[:i], gs[i:]
		}
		used += n
	}
	return gs, nil
}

// renderGuidelinesSkill is the skill that holds the guidelines AGENTS.md
// has no room for.
func renderGuidelinesSkill(gs []Guideline) string {
	var b strings.Builder
	b.WriteString("---\nname: " + GuidelinesSkill + "\n")
	b.WriteString("description: \"Use before changing this app's code: the app's own guidelines that do not fit in AGENTS.md.\"\n---\n")
	b.WriteString(generatedMarker + GuidelinesSkill + " (fletch ax sync writes this file from " + GuidelinesDir + "/*.md) -->\n\n")
	b.WriteString("# App guidelines\n")
	for _, g := range gs {
		fmt.Fprintf(&b, "\n<!-- %s/%s -->\n%s\n", GuidelinesDir, g.Name, g.Text)
	}
	return b.String()
}

// insertAfterFrontmatter puts line after a SKILL.md's frontmatter, or at
// the top when it has none.
func insertAfterFrontmatter(src, line string) string {
	src = strings.ReplaceAll(src, "\r\n", "\n")
	if rest, ok := strings.CutPrefix(src, "---\n"); ok {
		if i := strings.Index(rest, "\n---\n"); i >= 0 {
			end := len("---\n") + i + len("\n---\n")
			return src[:end] + line + "\n" + src[end:]
		}
	}
	return line + "\n" + src
}

// hasMarkerLine reports whether content has a line starting with marker.
func hasMarkerLine(content, marker string) bool {
	for line := range strings.Lines(content) {
		if strings.HasPrefix(line, marker) {
			return true
		}
	}
	return false
}

// UpgradeSkillName is the temporary skill `fletch upgrade` writes.
func UpgradeSkillName(from, to string) string {
	return "upgrade-" + Slug(from) + "-to-" + Slug(to)
}

// RenderUpgradeSkill renders the temporary upgrade skill: the marker that
// lets the next sync remove it, then body.
func RenderUpgradeSkill(from, to, body string) string {
	name := UpgradeSkillName(from, to)
	var b strings.Builder
	fmt.Fprintf(&b, "---\nname: %s\ndescription: %s\n---\n", name, yamlString(fmt.Sprintf("Use right after upgrading Fletch from %s to %s: the steps left to finish the upgrade.", from, to)))
	fmt.Fprintf(&b, "%sfrom=%s to=%s (fletch upgrade wrote this file; the next fletch ax sync removes it) -->\n\n", upgradeMarker, from, to)
	b.WriteString(strings.TrimSpace(body) + "\n")
	return b.String()
}

// syncer holds the state of one Sync run.
type syncer struct {
	dir string
	res *SyncResult
}

func (s *syncer) abs(rel string) string { return filepath.Join(s.dir, filepath.FromSlash(rel)) }

func (s *syncer) read(rel string) ([]byte, error) {
	b, err := os.ReadFile(s.abs(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

func (s *syncer) write(rel string, data []byte) error {
	p := s.abs(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return err
	}
	s.res.Wrote = append(s.res.Wrote, rel)
	return nil
}

func (s *syncer) remove(rel string) error {
	p := s.abs(rel)
	if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// The directory stays when the user keeps other files in it.
	_ = os.Remove(filepath.Dir(p))
	s.res.Removed = append(s.res.Removed, rel)
	return nil
}

func (s *syncer) warn(format string, args ...any) {
	s.res.Warnings = append(s.res.Warnings, fmt.Sprintf(format, args...))
}

// skillFiles reads the SKILL.md of each regular directory under rel.
func (s *syncer) skillFiles(rel string) (map[string]string, error) {
	entries, err := os.ReadDir(s.abs(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range entries {
		if !e.IsDir() || e.Type()&fs.ModeSymlink != 0 {
			continue
		}
		p := path.Join(rel, e.Name(), "SKILL.md")
		st, err := os.Lstat(s.abs(p))
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		b, err := os.ReadFile(s.abs(p))
		if err != nil {
			return nil, err
		}
		out[e.Name()] = string(b)
	}
	return out, nil
}

// syncOwnSkills writes the app-guidelines overflow skill and the copies of
// .ai/skills, prunes upgrade skills and stale copies, and returns every
// skill now under .agents/skills that Sync owns, by name.
func (s *syncer) syncOwnSkills(overflow []Guideline, topics []Skill) (map[string]string, error) {
	installed, err := s.skillFiles(SkillsDir)
	if err != nil {
		return nil, err
	}
	owned := map[string]string{}
	for name, content := range installed {
		if hasMarkerLine(content, upgradeMarker) {
			if err := s.remove(skillPath(name)); err != nil {
				return nil, err
			}
			delete(installed, name)
		}
	}

	guidelines := skillPath(GuidelinesSkill)
	switch content, ok := installed[GuidelinesSkill]; {
	case len(overflow) > 0 && ok && !hasMarkerLine(content, generatedMarker):
		s.warn("%s is your own file; the guidelines that do not fit in AGENTS.md were not written", guidelines)
	case len(overflow) > 0:
		text := renderGuidelinesSkill(overflow)
		if err := s.write(guidelines, []byte(text)); err != nil {
			return nil, err
		}
		owned[GuidelinesSkill] = text
	case ok && hasMarkerLine(content, generatedMarker):
		if err := s.remove(guidelines); err != nil {
			return nil, err
		}
	}

	user, err := s.skillFiles(UserSkillsDir)
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Sorted(mapKeys(user)) {
		src := path.Join(UserSkillsDir, name, "SKILL.md")
		switch content, ok := installed[name]; {
		case slices.ContainsFunc(topics, func(t Skill) bool { return t.Name == name }) || name == GuidelinesSkill:
			s.warn("%s has the name of a Fletch skill; rename it to have it copied", src)
			continue
		case ok && !hasMarkerLine(content, copiedMarker):
			s.warn("%s exists and is not a copy of %s; left alone", skillPath(name), src)
			continue
		}
		text := insertAfterFrontmatter(user[name], copiedMarker+src+" (fletch ax sync copies it here; edit the source) -->")
		if err := s.write(skillPath(name), []byte(text)); err != nil {
			return nil, err
		}
		owned[name] = text
	}
	for name, content := range installed {
		if _, still := user[name]; !still && hasMarkerLine(content, copiedMarker) {
			if err := s.remove(skillPath(name)); err != nil {
				return nil, err
			}
		}
	}
	return owned, nil
}

// syncClaudeSkills mirrors every skill Sync owns into .claude/skills when
// Claude Code is chosen, and removes the mirrors otherwise.
func (s *syncer) syncClaudeSkills(skills map[string]string, on bool) error {
	existing, err := s.skillFiles(claudeSkillsDir)
	if err != nil {
		return err
	}
	if on {
		for _, name := range slices.Sorted(mapKeys(skills)) {
			rel := path.Join(claudeSkillsDir, name, "SKILL.md")
			if content, ok := existing[name]; ok && !hasMarkerLine(content, mirrorMarker) {
				s.warn("%s is your own skill; the Fletch copy was not written", rel)
				continue
			}
			text := insertAfterFrontmatter(skills[name], mirrorMarker+skillPath(name)+" (fletch ax sync rewrites it) -->")
			if err := s.write(rel, []byte(text)); err != nil {
				return err
			}
		}
	}
	for name, content := range existing {
		if _, keep := skills[name]; (!on || !keep) && hasMarkerLine(content, mirrorMarker) {
			if err := s.remove(path.Join(claudeSkillsDir, name, "SKILL.md")); err != nil {
				return err
			}
		}
	}
	return nil
}

var fletchServer = map[string]any{"command": "fletch", "args": []string{"mcp"}}

// mergeJSON sets the value at keys in the JSON file rel and keeps every
// other key. A file that is not plain JSON (with comments, say) is left
// alone with a warning.
func (s *syncer) mergeJSON(rel string, set func(cfg map[string]any)) error {
	old, err := s.read(rel)
	if err != nil {
		return err
	}
	cfg := map[string]any{}
	if len(bytes.TrimSpace(old)) > 0 {
		if err := json.Unmarshal(old, &cfg); err != nil {
			s.warn("%s is not plain JSON (%v); add the fletch MCP server (command fletch, args [mcp]) by hand", rel, err)
			return nil
		}
	}
	set(cfg)
	b, err := marshal(cfg)
	if err != nil {
		return err
	}
	return s.write(rel, b)
}

func child(cfg map[string]any, key string) map[string]any {
	m, _ := cfg[key].(map[string]any)
	if m == nil {
		m = map[string]any{}
		cfg[key] = m
	}
	return m
}

// syncAgentConfigs writes the MCP server entry and rule file of each
// chosen agent. Claude Code reads .mcp.json, which every sync writes.
func (s *syncer) syncAgentConfigs(agents []string, rules []RuleEntry) error {
	for _, agent := range agents {
		var err error
		switch agent {
		case "cursor":
			err = s.mergeJSON(".cursor/mcp.json", func(cfg map[string]any) { child(cfg, "mcpServers")[MCPServerName] = fletchServer })
			if err == nil {
				err = s.writeCursorRule(rules)
			}
		case "codex":
			err = s.writeCodexConfig()
		case "gemini":
			err = s.mergeJSON(".gemini/settings.json", func(cfg map[string]any) {
				child(cfg, "mcpServers")[MCPServerName] = fletchServer
				if _, ok := cfg["contextFileName"]; !ok {
					cfg["contextFileName"] = "AGENTS.md"
				}
			})
		case "vscode":
			err = s.mergeJSON(".vscode/mcp.json", func(cfg map[string]any) {
				child(cfg, "servers")[MCPServerName] = map[string]any{"type": "stdio", "command": "fletch", "args": []string{"mcp"}}
			})
		case "opencode":
			err = s.mergeJSON("opencode.json", func(cfg map[string]any) {
				if _, ok := cfg["$schema"]; !ok {
					cfg["$schema"] = "https://opencode.ai/config.json"
				}
				child(cfg, "mcp")[MCPServerName] = map[string]any{"type": "local", "command": []string{"fletch", "mcp"}, "enabled": true}
			})
		}
		if err != nil {
			return err
		}
	}
	if !slices.Contains(agents, "cursor") {
		if old, err := s.read(cursorRuleFile); err == nil && hasMarkerLine(string(old), cursorMarker) {
			return s.remove(cursorRuleFile)
		}
	}
	return nil
}

func (s *syncer) writeCursorRule(rules []RuleEntry) error {
	old, err := s.read(cursorRuleFile)
	if err != nil {
		return err
	}
	if len(old) > 0 && !hasMarkerLine(string(old), cursorMarker) {
		s.warn("%s is your own rule; left alone", cursorRuleFile)
		return nil
	}
	var b strings.Builder
	b.WriteString("---\ndescription: Fletch app conventions, commands, and agent tools\nalwaysApply: true\n---\n")
	b.WriteString(cursorMarker + "\n\n")
	b.WriteString("Read `AGENTS.md` before changing code: its Fletch block has the layout, conventions, commands, and the tools of the `" + MCPServerName + "` MCP server.\n")
	b.WriteString("Topic skills for each subsystem are in `" + SkillsDir + "/`.\n")
	if len(rules) > 0 {
		b.WriteString("\nProject rules (`" + RulesIndexFile + "`): read a rule before changing files its globs match.\n\n")
		for _, r := range rules {
			globs := "all files"
			if len(r.Globs) > 0 {
				globs = "`" + strings.Join(r.Globs, "`, `") + "`"
			}
			fmt.Fprintf(&b, "- `%s`: %s (%s)\n", r.Path, r.Title, globs)
		}
	}
	return s.write(cursorRuleFile, []byte(b.String()))
}

// writeCodexConfig keeps a marker-delimited [mcp_servers.fletch] block in
// .codex/config.toml. A table of that name outside the block is the
// user's, and the block is not added.
func (s *syncer) writeCodexConfig() error {
	old, err := s.read(codexConfig)
	if err != nil {
		return err
	}
	text := strings.ReplaceAll(string(old), "\r\n", "\n")
	block := codexBegin + "\n[mcp_servers." + MCPServerName + "]\ncommand = \"fletch\"\nargs = [\"mcp\"]\n" + codexEnd + "\n"
	start := strings.Index(text, codexBegin)
	if start < 0 {
		if strings.Contains(text, "[mcp_servers."+MCPServerName+"]") {
			s.warn("%s already has [mcp_servers.%s]; left alone", codexConfig, MCPServerName)
			return nil
		}
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		if text != "" {
			text += "\n"
		}
		return s.write(codexConfig, []byte(text+block))
	}
	rel := strings.Index(text[start:], codexEnd)
	if rel < 0 {
		return fmt.Errorf("ax: %s has %q but no %q", codexConfig, codexBegin, codexEnd)
	}
	end := start + rel + len(codexEnd)
	if strings.HasPrefix(text[end:], "\n") {
		end++
	}
	return s.write(codexConfig, []byte(text[:start]+block+text[end:]))
}

func saveAXConfig(s *syncer, agents []string) error {
	b, err := marshal(AXConfig{Agents: agents})
	if err != nil {
		return err
	}
	return s.write(AXConfigFile, b)
}

// WriteUpgradeSkill writes the temporary upgrade skill under dir, and its
// Claude Code mirror when .fletch/ax.json chose claude. The next Sync
// removes both. It returns the files written.
func WriteUpgradeSkill(dir, from, to, body string) ([]string, error) {
	var res SyncResult
	s := &syncer{dir: dir, res: &res}
	name := UpgradeSkillName(from, to)
	text := RenderUpgradeSkill(from, to, body)
	if old, err := s.read(skillPath(name)); err != nil {
		return nil, err
	} else if len(old) > 0 && !hasMarkerLine(string(old), upgradeMarker) {
		return nil, fmt.Errorf("ax: %s exists and is not an upgrade skill", skillPath(name))
	}
	if err := s.write(skillPath(name), []byte(text)); err != nil {
		return nil, err
	}
	cfg, err := LoadAXConfig(dir)
	if err != nil {
		return res.Wrote, err
	}
	if slices.Contains(cfg.Agents, "claude") {
		rel := path.Join(claudeSkillsDir, name, "SKILL.md")
		if old, err := s.read(rel); err == nil && (len(old) == 0 || hasMarkerLine(string(old), mirrorMarker)) {
			if err := s.write(rel, []byte(insertAfterFrontmatter(text, mirrorMarker+skillPath(name)+" (fletch ax sync rewrites it) -->"))); err != nil {
				return res.Wrote, err
			}
		}
	}
	return res.Wrote, nil
}
