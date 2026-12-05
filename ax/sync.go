package ax

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// MaxAgentsLines is the line budget of the generated AGENTS.md block,
// markers included.
const MaxAgentsLines = 150

const (
	agentsEnd     = "<!-- fletch:end -->"
	agentsBeginAt = "<!-- fletch:begin"
	// DocsIndexFile is where Sync writes the docs index, under the app root.
	DocsIndexFile = ".fletch/docs.index.json"
	// MCPServerName is the server name in .mcp.json and in tool references.
	MCPServerName = "fletch"
)

// SyncInput is what `fletch ax sync` generates its files from.
type SyncInput struct {
	// Version is the Fletch version, such as "0.1.0-dev".
	Version string
	// Module is the app's module path, when known.
	Module string
	// Report is the app's `fletch ax inspect` document, when the app could
	// be inspected. Skills then list its elements and presets.
	Report *InspectReport
	// Docs are the bundled docs to index; nil skips the index.
	Docs fs.FS
	// Skills is the skills tree (the skills/ directory of the fletch
	// module) whose topic skills Sync writes; nil writes, lists, and
	// prunes no skills.
	Skills fs.FS
	// Sources are the modules other than Fletch the app resolves that ship
	// docs/ or skills/. Their skills are written, listed, and pruned with
	// Fletch's own (when Skills is set), and their docs are indexed as
	// <prefix>/<topic>.
	Sources []Source
	// SourcesPartial means the sources could not be listed: Sync then keeps
	// the managed skills of modules other than Fletch as they are.
	SourcesPartial bool
	// Modular selects the guidance for the modular layout (`modules/`,
	// `bootstrap/`). Sync sets it when the app root has either.
	Modular bool
	// Modules are the names of the app's modules; Sync reads them from
	// modules/*/module.go when nil.
	Modules []string
	// Agents are the agents to write files for, from Agents. Nil repeats
	// the choice recorded in .fletch/ax.json; non-nil records it.
	Agents []string
	// Guidelines are merged into AGENTS.md in order, as many as fit the
	// line budget; Sync reads .ai/guidelines/*.md when nil.
	Guidelines []Guideline
	// Rules are the project rules AGENTS.md points to; Sync reads
	// .ai/rules when it runs.
	Rules []RuleEntry

	userSkills []Skill
}

// MarkerVersion is the release a version belongs to, as written in the
// AGENTS.md begin marker: "0.1.0-dev" gives "v0.1.0".
func MarkerVersion(version string) string {
	v, _, _ := strings.Cut(strings.TrimPrefix(version, "v"), "-")
	return "v" + v
}

// RenderAgentsBlock renders the generated AGENTS.md block, markers included.
func RenderAgentsBlock(in SyncInput) string {
	block, _ := renderAgentsBlock(in)
	return block
}

// renderAgentsBlock renders the block and returns the guidelines it had no
// room for.
func renderAgentsBlock(in SyncInput) (string, []Guideline) {
	var b strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&b, format+"\n", args...) }
	line("<!-- fletch:begin %s -->", MarkerVersion(in.Version))
	line("## Fletch")
	line("")
	mod := ""
	if in.Module != "" {
		mod = fmt.Sprintf(" (module `%s`)", in.Module)
	}
	line("This app uses Fletch %s%s. `fletch ax sync` writes this block; edit outside the markers.", in.Version, mod)
	line("")
	line("### Layout")
	line("")
	layout := []string{
		"`main.go` calls `bootstrap.App().Main(ctx)`; `bootstrap/app.go` loads `config/`, opens the Nock database, and mounts each module with `app.Mount(...)`",
		"`modules/<name>/`: one vertical slice with `module.go`, `routes.go`, `handlers.go`, `service.go`, `schema.go`, `schema_gen.go`, `store.go`, `views/`, `jobs.go`, `events.go`, `policy.go`, and tests",
		"`config/`: the typed config struct and `*.yaml` (`environments/<env>.yaml`, `storage.yaml`), encrypted `credentials.yaml.enc`",
		"`database/`: `migrations/` (SQL with `-- +fletch up|down`, `snapshot.json`), `seeders/`, optional shared `schema.go`",
		"`ui/`: shared UI: `ui/layouts/` page shells (`<slot:head>`, `<slot:scripts>`), `ui/components/` Crest primitives, `ui/partials/` app fragments such as the nav, `ui/emails/` Crest email templates (render with `mail.RenderHTML` from `mailer/`); domain views stay in `modules/<name>/views/`",
		"`commands/`: app commands (`commands_gen.go` is generated); `resources/`: CSS and JS; `public/`, `storage/`, `tests/`",
		"`fletch.plugins.go`: Crest plugins; `.fletch/`: local cache and `scaffold.json`, gitignored except `state-manifest.json`",
	}
	if !in.Modular {
		layout = []string{
			"Older layout: `cmd/<name>/main.go` or `main.go` calls `app.New().Main(ctx)`; `app/app.go`: `fletch.New(...)` with `With*` options; `fletch new` writes the modular layout",
			"`app/routes.go`: every route; `app/api/`: JSON handlers and their typed inputs",
			"`app/pages/`, `app/components/`: Live pages and components, `x.go` + `x.crest` (+ generated `x_crest.go`)",
			"`app/jobs/`: Quiver job args and workers; `app/presets/`: image presets; `app/commands/`: app commands",
			"`db/schema.sql`, `db/migrations/`, `db/models/` (generated)",
			"`assets/` (`app.css`, `js/`, `img/`, `icons/`, `static/`, `gen/`); `fletch.plugins.go`: Crest plugins",
			"`.fletch/`: local cache, gitignored except `state-manifest.json`; `data/`: local SQLite and uploads, gitignored",
		}
	}
	for _, l := range layout {
		line("- %s", l)
	}
	line("")
	line("### Conventions")
	line("")
	generated := "`_crest.go`, `_bind.go`, `schema_gen.go`, `commands_gen.go`"
	if !in.Modular {
		generated = "`_crest.go`, `_bind.go`, `db/models/`, `assets/gen/`"
	}
	for _, l := range []string{
		"Pure Go: `CGO_ENABLED=0`, no Node.",
		"Every typed input has `Authorize(ctx) error` or embeds `fletch.Public`.",
		"Generated files (" + generated + ") are committed. Run `fletch gen`; never edit them.",
		"Diagnostics share one shape (`code`, `severity`, `file`, `line`, `col`, `message`, `hint`, `fix`); every `--json` command reports failures as `{\"error\":{\"code\",\"message\",\"hint\"}}`.",
		"Before calling a change done: `fletch check --json` and `go test ./...`.",
	} {
		line("- %s", l)
	}
	line("")
	line("### Commands")
	line("")
	commands := []string{
		"`fletch dev`: run with rebuild on save, CSS swap, an error overlay, and the dev dashboard",
		"`fletch build [--json]`: generate, build assets, and compile the app with `CGO_ENABLED=0`; `fletch mod sync`: point go.mod at a local Fletch checkout",
		"`fletch make module|handler|live|job|command|policy|migration|seeder <name>`: generate a module or one of its parts",
		"`fletch db generate <name>`: migration from the schema diff; `fletch db migrate|rollback|status|fresh|seed [--json]`: built-in migrator",
		"`fletch gen`: Crest, Nock `schema_gen.go`, binders, and command wiring; `fletch gen openapi` writes `openapi.json`",
		"`fletch check --json`: route, auth, template, asset, module-boundary, schema-drift, OpenAPI, and config checks",
		"`fletch config show|check|env-example`, `fletch credentials init|edit|show`: layered config and encrypted secrets",
		"`fletch storage ls|stat|put|get|rm|sign [--disk <name>]`: the configured storage disks",
		"`fletch jobs list|stats|retry|cancel|pause|resume`: the job queue",
		"`fletch assets build`: the production asset build into `public/dist/`",
		"`fletch <app command> [args]`: run an app command (built-in `serve`, `migrate`, `work`, `routes`, or one from `commands/`); `fletch app <command>` when it shares a name with a fletch command; `fletch help` lists them",
	}
	if !in.Modular {
		commands[3] = "`fletch db diff <name>` (Atlas, from `db/schema.sql`); `fletch db migrate|status`; `fletch db generate` once the app declares Nock schemas"
	}
	commands = append(commands,
		"`fletch state plan [--fail-on-remount]`: what a deploy does to live sessions (see `multi-node` docs)",
		"`fletch island build <name>`: build a TinyGo island under `islands/` and check its size budget",
		"`fletch lsp`: the Crest language server for editors (wraps gopls); `fletch docs search \"<query>\"`: bundled docs for this version",
		"`fletch ax inspect [section] [--json]`: one of all, subsystems, routes, live, jobs, pubsub, storage, config, db_connections, modules, schema, openapi, assets, images, elements, commands; `fletch ax sync [--agents=claude,cursor,...]` rewrites these files",
	)
	for _, l := range commands {
		line("- %s", l)
	}
	line("")
	line("### Tools")
	line("")
	line("Use the CLI form: it works the same in every client. The MCP tool of the same name is on server \"%s\" (`.mcp.json`).", MCPServerName)
	line("")
	line("| CLI | MCP | Needs | Returns |")
	line("| --- | --- | --- | --- |")
	for _, t := range Tools() {
		line("| `fletch inspect %s --json` | %s | %s | %s |", t.Name, mcpRef(t.Name), t.Needs, t.Summary)
	}
	if rep := in.Report; rep != nil || len(in.Modules) > 0 {
		line("")
		line("### Active setup")
		line("")
		if len(in.Modules) > 0 {
			line("- Modules: %s", codeList(in.Modules))
		}
		if rep != nil {
			names := make([]string, 0, len(rep.Subsystems))
			for name := range rep.Subsystems {
				names = append(names, name)
			}
			slices.Sort(names)
			parts := make([]string, len(names))
			for i, name := range names {
				parts[i] = name + "=" + rep.Subsystems[name].Provider
			}
			line("- Subsystems: %s", orNone(parts))
			if rep.Config != nil && rep.Config.Env != "" {
				line("- Config environment: `%s` (%d files)", rep.Config.Env, len(rep.Config.LoadedFiles))
			}
			if si := rep.Subsystems["storage"]; len(si.Disks) > 0 {
				disks := make([]string, len(si.Disks))
				for i, d := range si.Disks {
					disks[i] = "`" + d.Name + "` (" + d.Provider
					if d.Name == si.Default {
						disks[i] += ", default"
					}
					disks[i] += ")"
				}
				line("- Storage disks: %s", strings.Join(disks, ", "))
			}
			if rep.Jobs != nil && len(rep.Jobs.Kinds) > 0 {
				line("- Job kinds: %s", codeList(rep.Jobs.Kinds))
			}
			if rep.PubSub != nil && len(rep.PubSub.Topics) > 0 {
				line("- Pub/sub topics: %s", codeList(rep.PubSub.Topics))
			}
			tags := make([]string, len(rep.Elements))
			for i, e := range rep.Elements {
				tags[i] = "`<" + e.Tag + ">`"
			}
			line("- Elements: %s", orNone(tags))
			if rep.Images != nil {
				presets := make([]string, len(rep.Images.Presets))
				for i, p := range rep.Images.Presets {
					presets[i] = "`" + p.Name + "`"
				}
				line("- Image presets: %s", orNone(presets))
			}
			var cmds []string
			for _, c := range rep.Commands {
				if !c.BuiltIn && !c.Hidden {
					cmds = append(cmds, "`"+c.Name+"`")
				}
			}
			if len(rep.Commands) > 0 {
				line("- App commands: %s", orNone(cmds))
			}
		}
	}
	if len(in.Rules) > 0 {
		line("")
		line("### Project rules")
		line("")
		line("Read `%s` (%d rules) and every rule whose globs match the files you change. Record a new rule with the record_rule tool.", RulesIndexFile, len(in.Rules))
	}
	set, _ := in.skillSet()
	if skills := append(set.Skills, in.userSkills...); len(skills) > 0 {
		line("")
		line("### Skills")
		line("")
		for _, s := range skills {
			from := ""
			if s.Module != "" && s.Module != CoreModule {
				from = " (" + Source{Module: s.Module}.DocPrefix() + ")"
			}
			line("- `%s`%s: %s", skillPath(s.Name), from, s.Description)
		}
	}
	var overflow []Guideline
	if len(in.Guidelines) > 0 {
		// The heading, its blank lines, the pointer to the overflow skill,
		// and the end marker.
		room := MaxAgentsLines - strings.Count(b.String(), "\n") - 6
		var fit []Guideline
		fit, overflow = fitGuidelines(in.Guidelines, room)
		line("")
		line("### App guidelines")
		for _, g := range fit {
			line("")
			line("%s", g.Text)
		}
		if len(overflow) > 0 {
			line("")
			line("More app guidelines: `%s`.", skillPath(GuidelinesSkill))
		}
	}
	line("%s", agentsEnd)
	return b.String(), overflow
}

func mcpRef(tool string) string { return fmt.Sprintf("%s (MCP server %q)", tool, MCPServerName) }

func codeList(s []string) string {
	parts := make([]string, len(s))
	for i, x := range s {
		parts[i] = "`" + x + "`"
	}
	return orNone(parts)
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}

// MergeAgents puts block into an AGENTS.md, replacing an earlier generated
// block and keeping every byte outside the markers. With no block yet, it
// appends one.
func MergeAgents(existing []byte, block string) ([]byte, error) {
	start := bytes.Index(existing, []byte(agentsBeginAt))
	if start < 0 {
		if bytes.Contains(existing, []byte(agentsEnd)) {
			return nil, errors.New("ax: AGENTS.md has " + agentsEnd + " but no begin marker")
		}
		out := slices.Clone(existing)
		if len(out) > 0 {
			if !bytes.HasSuffix(out, []byte("\n")) {
				out = append(out, '\n')
			}
			out = append(out, '\n')
		}
		return append(out, block...), nil
	}
	rel := bytes.Index(existing[start:], []byte(agentsEnd))
	if rel < 0 {
		return nil, errors.New("ax: AGENTS.md has a fletch:begin marker but no " + agentsEnd)
	}
	end := start + rel + len(agentsEnd)
	out := slices.Clone(existing[:start])
	switch rest := existing[end:]; {
	case bytes.HasPrefix(rest, []byte("\r\n")):
		out = append(append(out, strings.TrimSuffix(block, "\n")...), "\r\n"...)
		end += 2
	case bytes.HasPrefix(rest, []byte("\n")):
		out = append(out, block...)
		end++
	default:
		out = append(out, block...)
	}
	return append(out, existing[end:]...), nil
}

// AgentsBlock returns the generated block of an AGENTS.md, markers included.
func AgentsBlock(agents []byte) (string, bool) {
	start := bytes.Index(agents, []byte(agentsBeginAt))
	if start < 0 {
		return "", false
	}
	rel := bytes.Index(agents[start:], []byte(agentsEnd))
	if rel < 0 {
		return "", false
	}
	return string(agents[start : start+rel+len(agentsEnd)]), true
}

func attrList(attrs []AttrInspect) string {
	parts := make([]string, 0, len(attrs))
	for _, a := range attrs {
		s := a.Name + " " + a.Type
		if a.Required {
			s += " (required)"
		}
		parts = append(parts, s)
	}
	return orNone(parts)
}

func ints(v []int) string {
	parts := make([]string, len(v))
	for i, n := range v {
		parts[i] = fmt.Sprint(n)
	}
	return strings.Join(parts, ", ")
}

// MergeMCPConfig adds the fletch server to a .mcp.json and keeps every
// other server and key.
func MergeMCPConfig(existing []byte) ([]byte, error) {
	cfg := map[string]any{}
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &cfg); err != nil {
			return nil, fmt.Errorf("ax: .mcp.json: %w", err)
		}
	}
	servers, _ := cfg["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers[MCPServerName] = map[string]any{"command": "fletch", "args": []string{"mcp"}}
	cfg["mcpServers"] = servers
	return marshal(cfg)
}

// SyncResult is what Sync changed under the app root.
type SyncResult struct {
	// Wrote lists the files written, slash-separated and relative.
	Wrote []string
	// Removed lists the files Sync owned and pruned: retired topic skills,
	// upgrade skills, stale copies and mirrors.
	Removed []string
	// Warnings name files Sync left alone because they are the user's.
	Warnings []string
}

// Sync writes AGENTS.md, the topic skills, .mcp.json, and the docs index
// under dir, then the files of the chosen agents: a mirror of the skills in
// .claude/skills, .cursor/mcp.json and .cursor/rules/fletch.mdc,
// .codex/config.toml, .gemini/settings.json, .vscode/mcp.json, and
// opencode.json. It merges .ai/guidelines into AGENTS.md, copies
// .ai/skills, and rewrites the .ai/rules index. Skills that carry the
// managed marker are rewritten in place and pruned when the skills tree
// drops them; any other skill directory is left alone. AGENTS.md is the
// only instructions file: Sync writes no CLAUDE.md.
func Sync(dir string, in SyncInput) (SyncResult, error) {
	var res SyncResult
	s := &syncer{dir: dir, res: &res}

	set, err := in.skillSet()
	if err != nil {
		return res, err
	}
	res.Warnings = append(res.Warnings, set.Warnings...)
	skills := set.Skills
	agents := in.Agents
	if agents == nil {
		cfg, err := LoadAXConfig(dir)
		if err != nil {
			return res, err
		}
		agents = cfg.Agents
	} else {
		if agents, err = ParseAgents(strings.Join(agents, ",")); err != nil {
			return res, err
		}
		if err := saveAXConfig(s, agents); err != nil {
			return res, err
		}
	}
	if in.Guidelines == nil {
		if in.Guidelines, err = LoadGuidelines(dir); err != nil {
			return res, err
		}
	}
	if in.Rules, err = WriteRuleIndex(dir); err != nil {
		return res, err
	}
	if len(in.Rules) > 0 {
		res.Wrote = append(res.Wrote, RulesIndexFile)
	}
	user, err := s.skillFiles(UserSkillsDir)
	if err != nil {
		return res, err
	}
	for _, name := range slices.Sorted(mapKeys(user)) {
		if _, desc, err := SkillFrontmatter(user[name]); err == nil && !slices.ContainsFunc(skills, func(t Skill) bool { return t.Name == name }) {
			in.userSkills = append(in.userSkills, Skill{Name: name, Description: desc})
		}
	}
	if in.Modules == nil {
		in.Modules = appModules(dir)
	}
	if !in.Modular {
		in.Modular = len(in.Modules) > 0 || exists(filepath.Join(dir, "modules")) || exists(filepath.Join(dir, "bootstrap", "app.go"))
	}
	block, overflow := renderAgentsBlock(in)
	if n := strings.Count(block, "\n"); n > MaxAgentsLines {
		return res, fmt.Errorf("ax: generated AGENTS.md block is %d lines, over the %d-line budget", n, MaxAgentsLines)
	}
	old, err := s.read("AGENTS.md")
	if err != nil {
		return res, err
	}
	agentsMD, err := MergeAgents(old, block)
	if err != nil {
		return res, err
	}
	if err := s.write("AGENTS.md", agentsMD); err != nil {
		return res, err
	}

	mirror := map[string]string{}
	if in.Skills != nil {
		plan, err := PlanSkillSet(dir, set)
		if err != nil {
			return res, err
		}
		for _, st := range plan {
			switch st.State {
			case SkillUserOwned:
			case SkillRetired:
				if err := s.remove(st.Path); err != nil {
					return res, err
				}
			default:
				i := slices.IndexFunc(skills, func(sk Skill) bool { return sk.Name == st.Name })
				text := RenderSkill(skills[i], in.Report)
				if err := s.write(st.Path, []byte(text)); err != nil {
					return res, err
				}
				mirror[st.Name] = text
			}
		}
	}
	owned, err := s.syncOwnSkills(overflow, skills)
	if err != nil {
		return res, err
	}
	maps.Copy(mirror, owned)
	if err := s.syncClaudeSkills(mirror, slices.Contains(agents, "claude")); err != nil {
		return res, err
	}

	oldMCP, err := s.read(".mcp.json")
	if err != nil {
		return res, err
	}
	mcp, err := MergeMCPConfig(oldMCP)
	if err != nil {
		return res, err
	}
	if err := s.write(".mcp.json", mcp); err != nil {
		return res, err
	}
	if err := s.syncAgentConfigs(agents, in.Rules); err != nil {
		return res, err
	}

	if in.Docs != nil || len(SourceIDs(in.Sources)) > 0 {
		ix, err := BuildSourcesDocIndex(in.Docs, in.Sources, in.Version)
		if err != nil {
			return res, err
		}
		b, err := json.Marshal(ix)
		if err != nil {
			return res, err
		}
		if err := s.write(DocsIndexFile, b); err != nil {
			return res, err
		}
	}
	return res, nil
}

// skillSet is the skills Sync writes: none without a skills tree, else
// Fletch's merged with those of the sources.
func (in SyncInput) skillSet() (SkillSet, error) {
	if in.Skills == nil {
		return SkillSet{}, nil
	}
	set, err := LoadSkillSet(in.Skills, in.Sources)
	set.Partial = in.SourcesPartial
	return set, err
}

// appModules lists the directories under dir/modules that hold a
// module.go, sorted.
func appModules(dir string) []string {
	entries, _ := os.ReadDir(filepath.Join(dir, "modules"))
	var out []string
	for _, e := range entries {
		if e.IsDir() && exists(filepath.Join(dir, "modules", e.Name(), "module.go")) {
			out = append(out, e.Name())
		}
	}
	return out
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
