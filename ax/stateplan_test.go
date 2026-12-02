package ax

import (
	"encoding/json"
	"testing"
)

func comp(typ, state, tpl string) StateComponent {
	return StateComponent{Package: "pages", Type: typ, File: "pages/" + typ + ".go", StateHash: state, TemplateHash: tpl}
}

func TestDiffState(t *testing.T) {
	base := StateManifest{Components: []StateComponent{
		comp("Same", "s1", "t1"), comp("Tpl", "s2", "t2"), comp("Shape", "s3", "t3"), comp("Gone", "s4", "t4"),
	}}.Sorted()
	cur := StateManifest{Components: []StateComponent{
		comp("Same", "s1", "t1"), comp("Tpl", "s2", "t2x"), comp("Shape", "s3x", "t3"), comp("New", "s5", "t5"),
	}}
	plan := DiffState(&base, cur)
	want := map[string]StateClass{"Same": StateResume, "Tpl": StateRerender, "Shape": StateRemount, "New": StateRemount, "Gone": StateRemount}
	if len(plan.Components) != len(want) || !plan.Baseline {
		t.Fatalf("plan = %+v", plan)
	}
	for _, e := range plan.Components {
		if want[e.Type] != e.Class {
			t.Errorf("%s = %s, want %s", e.Type, e.Class, want[e.Type])
		}
	}
	if plan.Resume != 1 || plan.Rerender != 1 || plan.Remount != 3 {
		t.Errorf("counts = %d/%d/%d", plan.Resume, plan.Rerender, plan.Remount)
	}
}

func TestDiffStateWithoutBaseline(t *testing.T) {
	plan := DiffState(nil, StateManifest{Components: []StateComponent{comp("A", "s", "t")}})
	if plan.Baseline || plan.Note == "" || plan.Remount != 1 || plan.Components[0].Class != StateRemount {
		t.Fatalf("plan = %+v", plan)
	}
	if b, _ := json.Marshal(DiffState(nil, StateManifest{})); string(b) == "" || plan.Components == nil {
		t.Fatal("empty plan must marshal with a components array")
	}
}

func TestParseStateManifest(t *testing.T) {
	m := StateManifest{Components: []StateComponent{comp("B", "1", "2"), comp("A", "1", "2")}}.Sorted()
	b, _ := json.Marshal(m)
	got, err := ParseStateManifest(b)
	if err != nil || got.Components[0].Type != "A" {
		t.Fatalf("got %+v, %v", got, err)
	}
	if _, err := ParseStateManifest([]byte(`{"version":9,"components":[]}`)); err == nil {
		t.Fatal("unknown version accepted")
	}
}

func TestStatePlanLiveOnlyDropsStaticViewsAndCounts(t *testing.T) {
	static := comp("Badge", "s", "t")
	static.Kind = KindStatic
	live := comp("Board", "s", "t")
	live.Kind = KindLive
	plan := DiffState(nil, StateManifest{Components: []StateComponent{static, live, comp("Legacy", "s", "t")}})
	if len(plan.Components) != 3 || plan.Remount != 3 {
		t.Fatalf("full plan = %+v", plan)
	}
	only := plan.LiveOnly()
	if len(only.Components) != 2 || only.Remount != 2 {
		t.Fatalf("live-only plan = %+v", only)
	}
	for _, e := range only.Components {
		if e.Type == "Badge" {
			t.Fatalf("static view kept: %+v", e)
		}
	}
	if len(plan.Components) != 3 {
		t.Fatal("LiveOnly changed the plan it was called on")
	}
}
