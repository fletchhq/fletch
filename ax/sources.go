package ax

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"
)

// CoreModule is Fletch's own module. Its docs keep unprefixed topic names
// and its skills come from the skills tree of SyncInput.Skills.
const CoreModule = "github.com/fletchhq/fletch"

// Source is a Go module other than Fletch whose docs/ and skills/
// directories `fletch ax sync`, `fletch docs`, and `fletch mcp` serve beside
// Fletch's own: sight, aikit, domains, tally, and any later module.
type Source struct {
	// Module is the module path, such as "github.com/fletchhq/sight".
	Module string
	// Version is the version the app resolves, empty for a local replace.
	Version string
	// Docs is the module's docs/ directory, or nil.
	Docs fs.FS
	// Skills is the module's skills/ directory, or nil.
	Skills fs.FS
}

var majorSuffix = regexp.MustCompile(`^v[0-9]+$`)

// DocPrefix is the topic prefix of the source's docs: the last element of
// its module path, skipping a /vN suffix ("sight" for
// github.com/fletchhq/sight).
func (s Source) DocPrefix() string {
	elems := strings.Split(s.Module, "/")
	last := elems[len(elems)-1]
	if majorSuffix.MatchString(last) && len(elems) > 1 {
		last = elems[len(elems)-2]
	}
	return last
}

// ID is the module path with its version, as the skill marker records it.
func (s Source) ID() string {
	if s.Version == "" {
		return s.Module
	}
	return s.Module + "@" + s.Version
}

// LoadModuleSkills reads the skills of a module's skills/ directory, sorted
// by name. Each directory skills/<pkg>/ that has a topics/ directory gives
// one skill per topics/<name>/SKILL.md, the layout of Fletch and of modules
// with several topics; any other skills/<name>/SKILL.md is the skill <name>.
func LoadModuleSkills(fsys fs.FS) ([]Skill, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("ax: skills: %w", err)
	}
	var out []Skill
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		topics := path.Join(e.Name(), "topics")
		if st, err := fs.Stat(fsys, topics); err == nil && st.IsDir() {
			ts, err := fs.ReadDir(fsys, topics)
			if err != nil {
				return nil, fmt.Errorf("ax: skills: %w", err)
			}
			for _, t := range ts {
				if !t.IsDir() {
					continue
				}
				s, err := loadSkillFile(fsys, path.Join(topics, t.Name(), "SKILL.md"), t.Name())
				if err != nil {
					return nil, err
				}
				out = append(out, s)
			}
			continue
		}
		p := path.Join(e.Name(), "SKILL.md")
		if _, err := fs.Stat(fsys, p); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		s, err := loadSkillFile(fsys, p, e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b Skill) int { return strings.Compare(a.Name, b.Name) })
	for i := 1; i < len(out); i++ {
		if out[i].Name == out[i-1].Name {
			return nil, fmt.Errorf("ax: skills: two skills are named %q", out[i].Name)
		}
	}
	return out, nil
}

func loadSkillFile(fsys fs.FS, p, dir string) (Skill, error) {
	b, err := fs.ReadFile(fsys, p)
	if err != nil {
		return Skill{}, fmt.Errorf("ax: skills: %w", err)
	}
	src := strings.ReplaceAll(string(b), "\r\n", "\n")
	name, desc, err := SkillFrontmatter(src)
	if err != nil {
		return Skill{}, fmt.Errorf("ax: %s: %w", p, err)
	}
	if name != dir {
		return Skill{}, fmt.Errorf("ax: %s: name %q does not match its directory", p, name)
	}
	return Skill{Name: name, Description: desc, Source: src}, nil
}

// SkillSet is the skills an app gets: Fletch's topic skills and those of
// every source.
type SkillSet struct {
	Skills []Skill
	// Warnings name source skills left out: a broken skills tree, or a
	// name an earlier skill took.
	Warnings []string
	// Partial means the sources could not be listed, so Sync neither
	// rewrites nor prunes a managed skill that came from a module other
	// than Fletch.
	Partial bool
}

// LoadSkillSet merges the topic skills of Fletch's skills tree (core, which
// may be nil) with the skills of each source, in that order. A source skill
// whose name is already taken is left out with a warning, as is every
// skill of a source whose tree does not load. The result is sorted by name.
// Fletch's skills record no version: the AGENTS.md block has it, and a
// release that leaves a skill's text alone leaves its file alone too.
func LoadSkillSet(core fs.FS, sources []Source) (SkillSet, error) {
	var set SkillSet
	if core != nil {
		skills, err := LoadSkills(core)
		if err != nil {
			return set, err
		}
		for _, s := range skills {
			s.Module = CoreModule
			set.Skills = append(set.Skills, s)
		}
	}
	for _, src := range sources {
		if src.Skills == nil {
			continue
		}
		skills, err := LoadModuleSkills(src.Skills)
		if err != nil {
			set.Warnings = append(set.Warnings, fmt.Sprintf("skipped the skills of %s: %v", src.ID(), err))
			continue
		}
		for _, s := range skills {
			if i := slices.IndexFunc(set.Skills, func(t Skill) bool { return t.Name == s.Name }); i >= 0 {
				set.Warnings = append(set.Warnings, fmt.Sprintf("skipped skill %q of %s: %s has a skill of that name", s.Name, src.ID(), set.Skills[i].Module))
				continue
			}
			s.Module, s.Version = src.Module, src.Version
			set.Skills = append(set.Skills, s)
		}
	}
	slices.SortStableFunc(set.Skills, func(a, b Skill) int { return strings.Compare(a.Name, b.Name) })
	return set, nil
}

// ManagedSkillSource returns the module a managed skill's marker names, or
// "" when the marker names none (skills written before sources existed,
// which all came from Fletch).
func ManagedSkillSource(content string) string {
	for line := range strings.Lines(content) {
		rest, ok := strings.CutPrefix(line, skillMarker)
		if !ok {
			continue
		}
		for f := range strings.FieldsSeq(rest) {
			if v, ok := strings.CutPrefix(f, "source="); ok {
				mod, _, _ := strings.Cut(v, "@")
				return mod
			}
		}
		return ""
	}
	return ""
}

// BuildSourcesDocIndex indexes Fletch's docs (core, which may be nil) under
// their own names and each source's docs as <prefix>/<path>, with the
// prefix from DocPrefix. Modules records the sources indexed.
func BuildSourcesDocIndex(core fs.FS, sources []Source, version string) (*DocIndex, error) {
	ix := &DocIndex{Version: version}
	if core != nil {
		if err := ix.add(core, ""); err != nil {
			return nil, err
		}
	}
	for _, src := range sources {
		if src.Docs == nil {
			continue
		}
		if err := ix.add(src.Docs, src.DocPrefix()); err != nil {
			return nil, err
		}
		ix.Modules = append(ix.Modules, src.ID())
	}
	ix.prepare()
	return ix, nil
}

// SourceIDs lists the ID of each source with docs, the way
// BuildSourcesDocIndex records them in DocIndex.Modules.
func SourceIDs(sources []Source) []string {
	var out []string
	for _, s := range sources {
		if s.Docs != nil {
			out = append(out, s.ID())
		}
	}
	return out
}
