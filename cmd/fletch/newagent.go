package main

import (
	"embed"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// templates are the values of fletch new --template.
var templates = []string{"web", "agent"}

//go:embed all:scaffoldagent
var scaffoldAgentFS embed.FS

// scaffoldAgent are the files --template agent adds to the scaffold, or
// writes in place of the scaffold's file at the same path.
var scaffoldAgent = loadTemplates(scaffoldAgentFS, "scaffoldagent")

// scaffoldAgentModules are the Fletch modules the agent template imports
// beyond scaffoldModules.
var scaffoldAgentModules = []string{
	"github.com/fletchhq/fletch/ai",
	"github.com/fletchhq/fletch/ai/agent",
	"github.com/fletchhq/fletch/ai/anthropic",
	"github.com/fletchhq/fletch/ai/converse",
	"github.com/fletchhq/fletch/ai/gemini",
	"github.com/fletchhq/fletch/ai/live",
	"github.com/fletchhq/fletch/ai/mcp",
	"github.com/fletchhq/fletch/ai/nock",
	"github.com/fletchhq/fletch/ai/openai",
	"github.com/fletchhq/fletch/live",
	"github.com/fletchhq/fletch/quiver",
}

// agentPatches are the edits --template agent makes to scaffold files it
// does not replace whole: old must occur once in the file.
var agentPatches = map[string][][2]string{
	"config/config.go": {{
		"\tStorage  StorageConfig  `yaml:\"storage\"`\n",
		"\tStorage  StorageConfig  `yaml:\"storage\"`\n\tAI       AIConfig       `yaml:\"ai\"`\n",
	}},
	"bootstrap/app.go": {{
		"\t\"{{module}}/modules/home\"\n",
		"\t\"{{module}}/modules/assistant\"\n\t\"{{module}}/modules/home\"\n",
	}, {
		"\tif err := app.Mount(\n\t\thome.New(db, \"{{name}}\"),\n\t); err != nil {\n",
		"\tnotes := home.New(db, \"{{name}}\")\n\tasst, err := assistant.New(ctx, cfg.AI, db, notes.Service())\n\tif err != nil {\n\t\treturn nil, fmt.Errorf(\"assistant: %w\", err)\n\t}\n\tif err := app.Mount(notes, asst); err != nil {\n",
	}},
}

// withAgent applies the agent template to the scaffold files in base.
func withAgent(base []scaffoldFile) []scaffoldFile {
	over := map[string]string{}
	for _, t := range scaffoldAgent {
		over[t.path] = t.content
	}
	out := make([]scaffoldFile, 0, len(base)+len(scaffoldAgent))
	for _, t := range base {
		if c, ok := over[t.path]; ok {
			out = append(out, scaffoldFile{t.path, c})
			delete(over, t.path)
			continue
		}
		for _, p := range agentPatches[t.path] {
			if strings.Count(t.content, p[0]) != 1 {
				panic(fmt.Sprintf("agent template: %s no longer holds %q", t.path, p[0]))
			}
			t.content = strings.Replace(t.content, p[0], p[1], 1)
		}
		out = append(out, t)
	}
	for _, t := range scaffoldAgent {
		if _, ok := over[t.path]; ok {
			out = append(out, t)
		}
	}
	return out
}

// mergeModFiles adds the require lines and go.sum of the modules in dirs,
// under root, to requires and sum. A module required twice keeps its higher
// version, as Go's minimal version selection would.
func mergeModFiles(root string, dirs []string, requires []string, sum []byte) ([]string, []byte) {
	have := map[string]bool{}
	for l := range strings.Lines(string(sum)) {
		have[l] = true
	}
	for _, d := range dirs {
		mod, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(d), "go.mod"))
		if err != nil {
			continue
		}
		req, _ := goModDirectives(string(mod))
		requires = append(requires, req...)
		s, _ := os.ReadFile(filepath.Join(root, filepath.FromSlash(d), "go.sum"))
		for l := range strings.Lines(string(s)) {
			if !have[l] {
				have[l] = true
				sum = append(sum, l...)
			}
		}
	}
	idx := map[string]int{}
	var out []string
	for _, r := range requires {
		f := strings.Fields(r)
		if i, ok := idx[f[0]]; ok {
			if len(f) > 1 && compareVersions(f[1], strings.Fields(out[i])[1]) > 0 {
				out[i] = r
			}
			continue
		}
		idx[f[0]] = len(out)
		out = append(out, r)
	}
	return out, sum
}

// compareVersions orders two module versions: release core numbers first,
// then a release above its pre-releases, then pre-releases as text, which
// orders pseudo-versions by time.
func compareVersions(a, b string) int {
	ca, pa, _ := strings.Cut(strings.TrimPrefix(a, "v"), "-")
	cb, pb, _ := strings.Cut(strings.TrimPrefix(b, "v"), "-")
	pa, _, _ = strings.Cut(pa, "+")
	pb, _, _ = strings.Cut(pb, "+")
	ca, _, _ = strings.Cut(ca, "+")
	cb, _, _ = strings.Cut(cb, "+")
	na, nb := strings.Split(ca, "."), strings.Split(cb, ".")
	for i := range max(len(na), len(nb)) {
		var x, y int
		if i < len(na) {
			x, _ = strconv.Atoi(na[i])
		}
		if i < len(nb) {
			y, _ = strconv.Atoi(nb[i])
		}
		if x != y {
			return x - y
		}
	}
	switch {
	case pa == pb:
		return 0
	case pa == "":
		return 1
	case pb == "":
		return -1
	}
	return strings.Compare(pa, pb)
}
