package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/fletchhq/fletch"
	"github.com/fletchhq/fletch/ax"
)

// ecosystemPrefix is the module path prefix of the standalone repositories
// whose docs and skills fletch serves beside its own.
const ecosystemPrefix = "github.com/fletchhq/"

// listedModule is one module of `go list -m -json all`.
type listedModule struct {
	Path    string
	Version string
	Dir     string
	Main    bool
	Replace *listedModule
}

// ecosystemSources lists the github.com/fletchhq modules other than Fletch
// that the app in the working directory resolves and that ship a docs/ or
// skills/ directory, sorted by path. ok is false when the go command could
// not list the modules; outside any module there are none to list. A module
// whose source is not on disk (not yet downloaded) is left out.
func ecosystemSources(ctx context.Context) (sources []ax.Source, ok bool) {
	cmd := exec.CommandContext(ctx, "go", "list", "-m", "-e", "-json", "all")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, strings.Contains(stderr.String(), "go.mod file not found")
	}
	return parseEcosystemModules(out), true
}

// parseEcosystemModules picks the sources out of `go list -m -json all`
// output, deduplicated by directory.
func parseEcosystemModules(out []byte) []ax.Source {
	dec := json.NewDecoder(bytes.NewReader(out))
	seen := map[string]bool{}
	var sources []ax.Source
	for {
		var m listedModule
		if err := dec.Decode(&m); err != nil {
			if !errors.Is(err, io.EOF) {
				return sources
			}
			break
		}
		if m.Main || m.Dir == "" || !isEcosystemModule(m.Path) {
			continue
		}
		version := m.Version
		if m.Replace != nil {
			version = m.Replace.Version
		}
		docs, skills := filepath.Join(m.Dir, "docs"), filepath.Join(m.Dir, "skills")
		hasDocs, hasSkills := isDir(docs), isDir(skills)
		if (!hasDocs && !hasSkills) || seen[m.Dir] {
			continue
		}
		seen[m.Dir] = true
		src := ax.Source{Module: m.Path, Version: version}
		if hasDocs {
			src.Docs = os.DirFS(docs)
		}
		if hasSkills {
			src.Skills = os.DirFS(skills)
		}
		sources = append(sources, src)
	}
	slices.SortFunc(sources, func(a, b ax.Source) int { return strings.Compare(a.Module, b.Module) })
	return sources
}

func isEcosystemModule(path string) bool {
	return strings.HasPrefix(path, ecosystemPrefix) && path != fletchModule && !strings.HasPrefix(path, fletchModule+"/")
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

// appSkillSet is the skills `fletch ax sync` writes for the app in the
// working directory: its Fletch version's and its ecosystem modules'.
func appSkillSet(ctx context.Context) (ax.SkillSet, error) {
	sources, ok := ecosystemSources(ctx)
	set, err := ax.LoadSkillSet(skillsFS(ctx), sources)
	set.Partial = !ok
	return set, err
}

// The ecosystem modules fletch's scaffolds import, and the versions they
// require, pinned to the releases this fletch was built and tested with.
const (
	aikitModule   = "github.com/fletchhq/aikit"
	sightModule   = "github.com/fletchhq/sight"
	domainsModule = "github.com/fletchhq/domains"
	staticModule  = "github.com/fletchhq/static"

	aikitVersion   = "v0.1.0"
	sightVersion   = "v0.1.0"
	domainsVersion = "v0.1.0"
	staticVersion  = "v0.1.0"
)

// requireVersion is the version a scaffold requires mod at: the pinned
// release of an ecosystem module, or this Fletch version for Fletch's own.
func requireVersion(mod string) string {
	for _, p := range [][2]string{{aikitModule, aikitVersion}, {sightModule, sightVersion}, {domainsModule, domainsVersion}, {staticModule, staticVersion}} {
		if mod == p[0] || strings.HasPrefix(mod, p[0]+"/") {
			return p[1]
		}
	}
	return "v" + fletch.Version
}
