package main

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/fletchhq/fletch/ax"
)

const codeSkillDrift = "W0516"

// checkSkills warns about managed skills under .agents/skills that differ
// from the skills of the app's Fletch version and of the ecosystem modules
// in its go.mod. An app with no managed skill is not checked.
func checkSkills(ctx context.Context, root string) []ax.Diagnostic {
	if !pathExists(filepath.Join(root, filepath.FromSlash(ax.SkillsDir))) {
		return nil
	}
	set, err := appSkillSet(ctx)
	if err != nil {
		return []ax.Diagnostic{diag(codeSkillDrift, ax.SeverityWarning, ax.SkillsDir, 1, 1, "skills: "+err.Error(), "run fletch ax sync")}
	}
	plan, err := ax.PlanSkillSet(root, set)
	if err != nil {
		return []ax.Diagnostic{diag(codeSkillDrift, ax.SeverityWarning, ax.SkillsDir, 1, 1, "skills: "+err.Error(), "run fletch ax sync")}
	}
	managed := false
	for _, st := range plan {
		if st.State == ax.SkillCurrent || st.State == ax.SkillStale || st.State == ax.SkillRetired {
			managed = true
		}
	}
	if !managed {
		return nil
	}
	const hint = "run fletch ax sync (or fletch upgrade) to rewrite the Fletch-managed skills"
	var diags []ax.Diagnostic
	for _, st := range plan {
		from := "this app's Fletch version"
		if st.Module != "" && st.Module != ax.CoreModule {
			from = "this app's " + st.Module
		}
		var msg string
		switch st.State {
		case ax.SkillStale:
			msg = fmt.Sprintf("Fletch-managed skill %q is out of date with %s", st.Name, from)
		case ax.SkillMissing:
			msg = fmt.Sprintf("%s has skill %q, which is not installed", from, st.Name)
		case ax.SkillRetired:
			msg = fmt.Sprintf("Fletch-managed skill %q is no longer part of %s", st.Name, from)
			if st.Module != "" && st.Module != ax.CoreModule {
				msg = fmt.Sprintf("Fletch-managed skill %q came from %s, which go.mod no longer resolves", st.Name, st.Module)
			}
		default:
			continue
		}
		diags = append(diags, diag(codeSkillDrift, ax.SeverityWarning, st.Path, 1, 1, msg, hint))
	}
	return diags
}
