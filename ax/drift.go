package ax

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	cliToolRef  = regexp.MustCompile(`fletch inspect ([A-Za-z0-9_-]+)`)
	mcpToolRef  = regexp.MustCompile(`([A-Za-z0-9_-]+) \(MCP server "` + MCPServerName + `"\)`)
	elementRef  = regexp.MustCompile("(?m)^- `<([^>]+)>`")
	elementLine = regexp.MustCompile("(?m)^- `<([^>]+)>` \\([^)]*\\): (.*)$")
	presetRef   = regexp.MustCompile("(?m)^- preset `([^`]+)`")
	mcpCallsRef = regexp.MustCompile(`mcp__` + MCPServerName + `__([A-Za-z0-9_]+)`)
)

// ToolRefs returns every tool a generated file names: `fletch inspect
// <tool>`, `<tool> (MCP server "fletch")`, and client-prefixed MCP names.
func ToolRefs(text string) []string {
	var out []string
	for _, re := range []*regexp.Regexp{cliToolRef, mcpToolRef, mcpCallsRef} {
		for _, m := range re.FindAllStringSubmatch(text, -1) {
			if !slices.Contains(out, m[1]) {
				out = append(out, m[1])
			}
		}
	}
	return out
}

// CheckDrift is the #844 rule: every tool a generated AGENTS.md or SKILL.md
// names must exist in the registry, the AGENTS.md block must fit its
// budget, and with a report, every element, element attribute, and preset
// a skill lists must be one the app has. files maps a path to its content.
func CheckDrift(files map[string]string, rep *InspectReport) []error {
	var errs []error
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		text := files[p]
		if strings.HasSuffix(p, "AGENTS.md") {
			block, ok := AgentsBlock([]byte(text))
			if !ok {
				errs = append(errs, fmt.Errorf("%s: no fletch block", p))
				continue
			}
			if n := strings.Count(block, "\n") + 1; n > MaxAgentsLines {
				errs = append(errs, fmt.Errorf("%s: generated block is %d lines, over %d", p, n, MaxAgentsLines))
			}
			text = block
		}
		for _, name := range ToolRefs(text) {
			if _, ok := LookupTool(name); !ok {
				errs = append(errs, fmt.Errorf("%s: names tool %q, which the registry does not have", p, name))
			}
		}
		if rep == nil {
			continue
		}
		for _, m := range elementRef.FindAllStringSubmatch(text, -1) {
			if !slices.ContainsFunc(rep.Elements, func(e ElementInspect) bool { return e.Tag == m[1] }) {
				errs = append(errs, fmt.Errorf("%s: lists element <%s>, which ax_inspect does not report", p, m[1]))
			}
		}
		for _, m := range elementLine.FindAllStringSubmatch(text, -1) {
			i := slices.IndexFunc(rep.Elements, func(e ElementInspect) bool { return e.Tag == m[1] })
			if i < 0 || m[2] == "none" {
				continue
			}
			for _, attr := range strings.Split(m[2], ", ") {
				name, _, _ := strings.Cut(attr, " ")
				if !slices.ContainsFunc(rep.Elements[i].Attrs, func(a AttrInspect) bool { return a.Name == name }) {
					errs = append(errs, fmt.Errorf("%s: lists attribute %s of <%s>, which ax_inspect does not report", p, name, m[1]))
				}
			}
		}
		for _, m := range presetRef.FindAllStringSubmatch(text, -1) {
			if rep.Images == nil || !slices.ContainsFunc(rep.Images.Presets, func(pr PresetInspect) bool { return pr.Name == m[1] }) {
				errs = append(errs, fmt.Errorf("%s: lists preset %q, which ax_inspect does not report", p, m[1]))
			}
		}
	}
	return errs
}
