package ax

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// StateManifestVersion is the schema version of a state manifest.
const StateManifestVersion = 1

// StateManifestFile is where `fletch state plan --write-manifest` keeps the
// baseline, under the app root.
const StateManifestFile = ".fletch/state-manifest.json"

// StateClass says what a deploy does to the live sessions of one component.
type StateClass string

const (
	// StateResume means state and template are unchanged; sessions resume as is.
	StateResume StateClass = "resume"
	// StateRerender means state is unchanged and the template changed; sessions
	// re-render their slots in place and keep their state.
	StateRerender StateClass = "rerender"
	// StateRemount means the state shape changed, or the component was added or
	// removed; sessions mount again from scratch (or from Recover).
	StateRemount StateClass = "remount"
)

// StateKind says whether a component holds session state.
type StateKind string

const (
	// KindLive means the type has a Mount(*live.Ctx) method and holds state for
	// each session. An empty kind means live, for manifests written before
	// kinds existed.
	KindLive StateKind = "live"
	// KindStatic marks a Crest view or component that renders slots but never
	// mounts, so a deploy has nothing to resume.
	KindStatic StateKind = "static"
)

// StateComponent is the fingerprint of one Live component or static view.
type StateComponent struct {
	Package      string    `json:"package"`
	Type         string    `json:"type"`
	File         string    `json:"file"`
	Kind         StateKind `json:"kind,omitempty"`
	StateHash    string    `json:"state_hash"`
	TemplateHash string    `json:"template_hash"`
}

// Key identifies a component across manifests.
func (c StateComponent) Key() string { return c.Package + "." + c.Type }

// StateManifest is the baseline `fletch state plan` compares against. Its
// components are sorted by package and type, so equal source gives equal bytes.
type StateManifest struct {
	Version    int              `json:"version"`
	Components []StateComponent `json:"components"`
}

// Sorted returns the manifest with its components in canonical order.
func (m StateManifest) Sorted() StateManifest {
	m.Version = StateManifestVersion
	m.Components = slices.Clone(m.Components)
	if m.Components == nil {
		m.Components = []StateComponent{}
	}
	slices.SortFunc(m.Components, func(a, b StateComponent) int { return strings.Compare(a.Key(), b.Key()) })
	return m
}

// ParseStateManifest decodes a manifest and rejects an unknown version.
func ParseStateManifest(b []byte) (StateManifest, error) {
	var m StateManifest
	if err := json.Unmarshal(b, &m); err != nil {
		return m, fmt.Errorf("ax: state manifest: %w", err)
	}
	if m.Version != StateManifestVersion {
		return m, fmt.Errorf("ax: state manifest version %d, want %d", m.Version, StateManifestVersion)
	}
	return m.Sorted(), nil
}

// StatePlanEntry is the verdict for one component.
type StatePlanEntry struct {
	Package string     `json:"package"`
	Type    string     `json:"type"`
	File    string     `json:"file,omitempty"`
	Kind    StateKind  `json:"kind,omitempty"`
	Class   StateClass `json:"class"`
	Reason  string     `json:"reason"`
}

// StatePlan is the result of `fletch state plan` and the state_plan tool.
type StatePlan struct {
	// Baseline says whether a baseline manifest was found. Without one every
	// component is a remount.
	Baseline   bool             `json:"baseline"`
	Note       string           `json:"note,omitempty"`
	Components []StatePlanEntry `json:"components"`
	Resume     int              `json:"resume"`
	Rerender   int              `json:"rerender"`
	Remount    int              `json:"remount"`
}

// DiffState classifies every component of current against baseline. A nil
// baseline classifies all of them as remount.
func DiffState(baseline *StateManifest, current StateManifest) StatePlan {
	plan := StatePlan{Baseline: baseline != nil, Components: []StatePlanEntry{}}
	old := map[string]StateComponent{}
	if baseline != nil {
		for _, c := range baseline.Components {
			old[c.Key()] = c
		}
	} else {
		plan.Note = "no baseline manifest; run `fletch state plan --write-manifest` to record one"
	}
	seen := map[string]bool{}
	for _, c := range current.Sorted().Components {
		seen[c.Key()] = true
		e := StatePlanEntry{Package: c.Package, Type: c.Type, File: c.File, Kind: c.Kind}
		b, ok := old[c.Key()]
		switch {
		case baseline == nil:
			e.Class, e.Reason = StateRemount, "no baseline to compare with"
		case !ok:
			e.Class, e.Reason = StateRemount, "component added"
		case b.StateHash != c.StateHash:
			e.Class, e.Reason = StateRemount, "state shape changed"
		case b.TemplateHash != c.TemplateHash:
			e.Class, e.Reason = StateRerender, "template changed, state unchanged"
		default:
			e.Class, e.Reason = StateResume, "state and template unchanged"
		}
		plan.Components = append(plan.Components, e)
	}
	if baseline != nil {
		for _, b := range baseline.Components {
			if !seen[b.Key()] {
				plan.Components = append(plan.Components, StatePlanEntry{
					Package: b.Package, Type: b.Type, File: b.File, Kind: b.Kind, Class: StateRemount, Reason: "component removed",
				})
			}
		}
	}
	slices.SortFunc(plan.Components, func(a, b StatePlanEntry) int {
		return strings.Compare(a.Package+"."+a.Type, b.Package+"."+b.Type)
	})
	return plan.recount()
}

func (p StatePlan) recount() StatePlan {
	p.Resume, p.Rerender, p.Remount = 0, 0, 0
	for _, e := range p.Components {
		switch e.Class {
		case StateResume:
			p.Resume++
		case StateRerender:
			p.Rerender++
		default:
			p.Remount++
		}
	}
	return p
}

// LiveOnly returns the plan without static views, and counts only what is
// left. It is what `fletch state plan` reports unless given --all.
func (p StatePlan) LiveOnly() StatePlan {
	p.Components = slices.DeleteFunc(slices.Clone(p.Components), func(e StatePlanEntry) bool { return e.Kind == KindStatic })
	return p.recount()
}
