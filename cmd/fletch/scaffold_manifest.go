package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
)

const scaffoldManifestPath = ".fletch/scaffold.json"

// scaffoldManifest records what `fletch new` wrote, so `fletch upgrade` has
// the base of a 3-way merge for every file the scaffold owns.
type scaffoldManifest struct {
	Schema         int                     `json:"schema"`
	FletchVersion  string                  `json:"fletch_version"`
	Name           string                  `json:"name"`
	Module         string                  `json:"module"`
	FletchPath     string                  `json:"fletch_path,omitempty"`
	SingleConfig   bool                    `json:"single_config,omitempty"`
	JS             string                  `json:"js,omitempty"`
	PackageManager string                  `json:"package_manager,omitempty"`
	Template       string                  `json:"template,omitempty"`
	Files          map[string]scaffoldBase `json:"files"`
	Generated      []string                `json:"generated"`
}

// scaffoldBase is the scaffold's version of one editable file.
type scaffoldBase struct {
	SHA256  string `json:"sha256"`
	Content string `json:"content"`
}

func newScaffoldBase(content string) scaffoldBase {
	sum := sha256.Sum256([]byte(content))
	return scaffoldBase{SHA256: hex.EncodeToString(sum[:]), Content: content}
}

// isGeneratedOnly reports whether a file is rewritten by fletch gen or
// fletch ax sync rather than edited by hand, so upgrade regenerates it.
func isGeneratedOnly(rel, content string) bool {
	base := path.Base(rel)
	switch {
	case strings.HasSuffix(base, "_crest.go"), strings.HasSuffix(base, "_gen.go"):
		return true
	case base == "AGENTS.md", base == ".mcp.json":
		return true
	}
	if name, ok := skillDir(rel); ok {
		return ax.IsManagedSkill(name, content)
	}
	return strings.HasPrefix(content, "// Code generated")
}

// skillDir returns <name> for .agents/skills/<name>/SKILL.md.
func skillDir(rel string) (string, bool) {
	rest, ok := strings.CutPrefix(rel, ax.SkillsDir+"/")
	if !ok {
		return "", false
	}
	name, file, ok := strings.Cut(rest, "/")
	return name, ok && file == "SKILL.md"
}

// scaffoldTargetsWith splits the current scaffold templates for an app made
// with the variant v into the editable files, which upgrade merges, and the
// generated-only paths.
func scaffoldTargetsWith(name, module string, v scaffoldVariant) (editable map[string]string, generated []string) {
	editable = map[string]string{}
	r := scaffoldReplacer(name, module, v)
	for _, t := range scaffoldTemplatesWith(v) {
		p := strings.ReplaceAll(t.path, "{{name}}", name)
		content := r.Replace(t.content)
		if isGeneratedOnly(p, content) {
			generated = append(generated, p)
			continue
		}
		editable[p] = content
	}
	return editable, generated
}

func newScaffoldManifest(name, module, fletchPath string) scaffoldManifest {
	return newScaffoldManifestFor(name, module, fletchPath, false)
}

func newScaffoldManifestFor(name, module, fletchPath string, single bool) scaffoldManifest {
	return newScaffoldManifestWith(name, module, fletchPath, scaffoldVariant{single: single})
}

func newScaffoldManifestWith(name, module, fletchPath string, v scaffoldVariant) scaffoldManifest {
	editable, generated := scaffoldTargetsWith(name, module, v)
	m := scaffoldManifest{
		Schema:         1,
		FletchVersion:  fletch.Version,
		Name:           name,
		Module:         module,
		Files:          map[string]scaffoldBase{},
		Generated:      generated,
		SingleConfig:   v.single,
		PackageManager: v.pm,
	}
	if v.template != "web" {
		m.Template = v.template
	}
	if v.js != "esbuild" {
		m.JS = v.js
	}
	if fletchPath != "" {
		if abs, err := filepath.Abs(fletchPath); err == nil {
			m.FletchPath = filepath.ToSlash(abs)
		}
	}
	for p, c := range editable {
		m.Files[p] = newScaffoldBase(c)
	}
	return m
}

// variant is the scaffold variant the app was made with.
func (m scaffoldManifest) variant() scaffoldVariant {
	return scaffoldVariant{single: m.SingleConfig, js: m.JS, pm: m.PackageManager, template: m.Template}
}

func readScaffoldManifest(dir string) (scaffoldManifest, error) {
	var m scaffoldManifest
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(scaffoldManifestPath)))
	if err != nil {
		return m, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return m, err
	}
	if m.Files == nil {
		m.Files = map[string]scaffoldBase{}
	}
	return m, nil
}

func writeScaffoldManifest(dir string, m scaffoldManifest) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(dir, filepath.FromSlash(scaffoldManifestPath))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0o644)
}
