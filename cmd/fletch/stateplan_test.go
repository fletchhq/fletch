package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	fletchdocs "github.com/fletchhq/fletch/docs"

	"github.com/fletchhq/fletch/ax"
)

const boardGo = `package pages

import "github.com/fletchhq/fletch/live"

// Board is a page.
type Board struct {
	// Items are shown.
	Items []string ` + "`json:\"items\"`" + `
	Open  live.Local[bool]
}

func (b *Board) Mount(c *live.Ctx) error { return nil }
`

const boardCrest = "<ul>{for _, i := range b.Items key i}<li>{i}</li>{end}</ul>\n"

const plainGo = `package pages

type Helper struct{ N int }

func (h *Helper) Mount() error { return nil }
`

func stateApp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	put(t, dir, "go.mod", "module example.com/app\n\ngo 1.27\n")
	put(t, dir, "pages/board.go", boardGo)
	put(t, dir, "pages/board.crest", boardCrest)
	put(t, dir, "pages/helper.go", plainGo)
	put(t, dir, "pages/board_test.go", "package pages\n\ntype Fake struct{}\nfunc (Fake) Mount(c *live.Ctx) error { return nil }\n")
	return dir
}

func put(t *testing.T, dir, name, content string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func statePlan(t *testing.T, args ...string) (ax.StatePlan, int, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(append([]string{"state", "plan", "--json"}, args...), &out, &errOut)
	var plan ax.StatePlan
	if code == 0 || strings.HasPrefix(out.String(), "{") {
		if err := json.Unmarshal(out.Bytes(), &plan); err != nil {
			t.Fatalf("exit %d, output %q, stderr %q: %v", code, out.String(), errOut.String(), err)
		}
	}
	return plan, code, errOut.String()
}

func classOf(plan ax.StatePlan, typ string) ax.StateClass {
	for _, e := range plan.Components {
		if e.Type == typ {
			return e.Class
		}
	}
	return ""
}

func writeBaseline(t *testing.T, dir string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if code := run([]string{"state", "plan", dir, "--write-manifest"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
}

func TestStatePlanNoBaselineAndWriteManifest(t *testing.T) {
	dir := stateApp(t)
	plan, code, _ := statePlan(t, dir)
	if code != 0 || plan.Baseline || !strings.Contains(plan.Note, "--write-manifest") || classOf(plan, "Board") != ax.StateRemount || len(plan.Components) != 1 {
		t.Fatalf("code %d plan %+v", code, plan)
	}
	var out, errOut bytes.Buffer
	if code := run([]string{"state", "plan", dir, "--write-manifest"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "wrote") {
		t.Fatalf("exit %d: %s %s", code, out.String(), errOut.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, ".fletch", "state-manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := ax.ParseStateManifest(b)
	if err != nil || len(m.Components) != 1 || m.Components[0].Package != "example.com/app/pages" || m.Components[0].File != "pages/board.go" {
		t.Fatalf("manifest %s: %v", b, err)
	}
	if len(m.Components[0].StateHash) != 64 || len(m.Components[0].TemplateHash) != 64 {
		t.Fatalf("hashes %+v", m.Components[0])
	}
	plan, _, _ = statePlan(t, dir)
	if !plan.Baseline || classOf(plan, "Board") != ax.StateResume {
		t.Fatalf("plan %+v", plan)
	}
}

func TestStatePlanWriteToCustomPath(t *testing.T) {
	dir := stateApp(t)
	custom := filepath.Join(t.TempDir(), "m.json")
	var out, errOut bytes.Buffer
	if code := run([]string{"state", "plan", dir, "--write-manifest=" + custom}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	plan, code, _ := statePlan(t, dir, "--baseline", custom)
	if code != 0 || classOf(plan, "Board") != ax.StateResume {
		t.Fatalf("plan %+v", plan)
	}
	if _, code, stderr := statePlan(t, dir, "--baseline", filepath.Join(dir, "missing.json")); code != 1 || stderr == "" {
		t.Fatalf("missing explicit baseline: exit %d %q", code, stderr)
	}
}

func TestStatePlanResumeOnCommentOnlyChange(t *testing.T) {
	dir := stateApp(t)
	writeBaseline(t, dir)
	changed := strings.Replace(boardGo, "// Board is a page.", "// Board is a page; reworded.\n// More notes.", 1)
	changed = strings.Replace(changed, " return nil }", "\n\t_ = 1\n\treturn nil\n}", 1)
	changed = strings.Replace(changed, "Open  live", "Open       live", 1)
	put(t, dir, "pages/board.go", changed)
	plan, _, _ := statePlan(t, dir)
	if classOf(plan, "Board") != ax.StateResume {
		t.Fatalf("plan %+v", plan)
	}
}

func TestStatePlanRerenderOnTemplateChange(t *testing.T) {
	dir := stateApp(t)
	writeBaseline(t, dir)
	put(t, dir, "pages/board.crest", "<ol>{for _, i := range b.Items key i}<li>{i}</li>{end}</ol>\n")
	plan, _, _ := statePlan(t, dir)
	if classOf(plan, "Board") != ax.StateRerender || plan.Rerender != 1 {
		t.Fatalf("plan %+v", plan)
	}
}

func TestStatePlanUsesGeneratedFingerprints(t *testing.T) {
	dir := stateApp(t)
	put(t, dir, "pages/board_crest.go", "package pages\n\nvar t0 = slot.Template{\n\tFingerprint: \"aaaa\",\n}\n")
	writeBaseline(t, dir)
	put(t, dir, "pages/board.crest", boardCrest+"<!-- edited, not regenerated -->\n")
	if plan, _, _ := statePlan(t, dir); classOf(plan, "Board") != ax.StateResume {
		t.Fatalf("plan %+v", plan)
	}
	put(t, dir, "pages/board_crest.go", "package pages\n\nvar t0 = slot.Template{\n\tFingerprint: \"bbbb\",\n}\n")
	if plan, _, _ := statePlan(t, dir); classOf(plan, "Board") != ax.StateRerender {
		t.Fatalf("plan %+v", plan)
	}
}

func TestStatePlanRemount(t *testing.T) {
	cases := map[string]func(string) string{
		"field added":   func(s string) string { return strings.Replace(s, "Open  live", "Count int\n\tOpen  live", 1) },
		"field renamed": func(s string) string { return strings.Replace(s, "Items []string", "Rows []string", 1) },
		"type changed":  func(s string) string { return strings.Replace(s, "[]string", "[]int", 1) },
		"tag changed":   func(s string) string { return strings.Replace(s, `json:"items"`, `json:"rows"`, 1) },
		"embedded":      func(s string) string { return strings.Replace(s, "Open  live", "sync.Mutex\n\tOpen  live", 1) },
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			dir := stateApp(t)
			writeBaseline(t, dir)
			changed := edit(boardGo)
			if changed == boardGo {
				t.Fatal("edit did not apply")
			}
			put(t, dir, "pages/board.go", changed)
			plan, _, _ := statePlan(t, dir)
			if classOf(plan, "Board") != ax.StateRemount {
				t.Fatalf("plan %+v", plan)
			}
		})
	}
}

func TestStatePlanAddedAndRemoved(t *testing.T) {
	dir := stateApp(t)
	writeBaseline(t, dir)
	put(t, dir, "pages/extra.go", "package pages\n\nimport \"github.com/fletchhq/fletch/live\"\n\ntype Extra struct{}\n\nfunc (e *Extra) Mount(c *live.Ctx) error { return nil }\n")
	plan, _, _ := statePlan(t, dir)
	if classOf(plan, "Extra") != ax.StateRemount || classOf(plan, "Board") != ax.StateResume {
		t.Fatalf("added: %+v", plan)
	}
	os.Remove(filepath.Join(dir, "pages", "board.go"))
	os.Remove(filepath.Join(dir, "pages", "board.crest"))
	plan, _, _ = statePlan(t, dir)
	var removed *ax.StatePlanEntry
	for i, e := range plan.Components {
		if e.Type == "Board" {
			removed = &plan.Components[i]
		}
	}
	if removed == nil || removed.Class != ax.StateRemount || removed.Reason != "component removed" {
		t.Fatalf("removed: %+v", plan)
	}
}

func TestStatePlanFailOnRemount(t *testing.T) {
	dir := stateApp(t)
	writeBaseline(t, dir)
	var out, errOut bytes.Buffer
	if code := run([]string{"state", "plan", dir, "--fail-on-remount"}, &out, &errOut); code != 0 {
		t.Fatalf("unchanged: exit %d %s", code, errOut.String())
	}
	put(t, dir, "pages/board.go", strings.Replace(boardGo, "[]string", "[]int", 1))
	out.Reset()
	errOut.Reset()
	if code := run([]string{"state", "plan", dir, "--fail-on-remount"}, &out, &errOut); code != 1 || !strings.Contains(errOut.String(), "remount") || !strings.Contains(out.String(), "remount   pages.Board") {
		t.Fatalf("changed: exit %d out %q err %q", code, out.String(), errOut.String())
	}
}

func TestStatePlanUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run([]string{"state"}, &out, &errOut); code != 2 {
		t.Fatalf("exit %d", code)
	}
}

func TestStatePlanTaskflow(t *testing.T) {
	root := filepath.Join("..", "..", "examples", "taskflow")
	plan, code, stderr := statePlan(t, root)
	if code != 0 || len(plan.Components) != 1 {
		t.Fatalf("exit %d %s plan %+v", code, stderr, plan)
	}
	e := plan.Components[0]
	if e.Type != "TaskBoard" || e.File != "app/pages/task_board.go" || e.Class != ax.StateRemount || plan.Baseline {
		t.Fatalf("entry %+v", e)
	}
	manifest := filepath.Join(t.TempDir(), "m.json")
	var out, errOut bytes.Buffer
	if code := run([]string{"state", "plan", root, "--write-manifest=" + manifest}, &out, &errOut); code != 0 {
		t.Fatal(errOut.String())
	}
	plan, code, _ = statePlan(t, root, "--baseline", manifest, "--fail-on-remount")
	if code != 0 || plan.Resume != 1 {
		t.Fatalf("exit %d plan %+v", code, plan)
	}
}

func TestStatePlanToolAndDocs(t *testing.T) {
	dir := stateApp(t)
	wd, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	var out, errOut bytes.Buffer
	if code := run([]string{"inspect", "state_plan", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d %s", code, errOut.String())
	}
	var plan ax.StatePlan
	if err := json.Unmarshal(out.Bytes(), &plan); err != nil || len(plan.Components) != 1 {
		t.Fatalf("%s: %v", out.String(), err)
	}
}

func TestDocsSearchFindsMultiNode(t *testing.T) {
	ix, err := ax.BuildDocIndex(fletchdocs.FS, "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"sticky routing pgnotify nats state plan", "fail-on-remount state manifest", "quiver_schedules skip locked notify"} {
		found := false
		for _, h := range ix.Search(q, 3) {
			found = found || h.Path == "multi-node.md"
		}
		if !found {
			t.Errorf("%q: no multi-node.md hit in the top 3", q)
		}
	}
}

const badgeGo = `package pages

import "github.com/fletchhq/fletch/crest/slot"

type Badge struct{ Label string }

func (b *Badge) RenderSlots(t *slot.Track) slot.Rendered { return slot.Rendered{} }
`

func TestStatePlanDefaultsToLiveComponentsAndAllAddsStaticViews(t *testing.T) {
	dir := stateApp(t)
	put(t, dir, "pages/badge.go", badgeGo)

	plan, code, _ := statePlan(t, dir)
	if code != 0 || len(plan.Components) != 1 || plan.Components[0].Type != "Board" || plan.Components[0].Kind != ax.KindLive || plan.Remount != 1 {
		t.Fatalf("default: code %d plan %+v", code, plan)
	}

	plan, code, _ = statePlan(t, dir, "--all")
	if code != 0 || len(plan.Components) != 2 || plan.Remount != 2 {
		t.Fatalf("--all: code %d plan %+v", code, plan)
	}
	for _, e := range plan.Components {
		want := ax.KindStatic
		if e.Type == "Board" {
			want = ax.KindLive
		}
		if e.Kind != want {
			t.Errorf("%s kind = %q, want %q", e.Type, e.Kind, want)
		}
	}

	var out, errOut bytes.Buffer
	if code := run([]string{"state", "plan", dir, "--write-manifest"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	plan, _, _ = statePlan(t, dir)
	if len(plan.Components) != 1 || plan.Resume != 1 {
		t.Fatalf("with a baseline written without --all, the default plan = %+v", plan)
	}
	plan, _, _ = statePlan(t, dir, "--all")
	if len(plan.Components) != 2 || plan.Resume != 2 {
		t.Fatalf("with a baseline, --all = %+v", plan)
	}
}

const otherCtxGo = `package pages

import (
	"example.com/app/otherpkg"
	"github.com/fletchhq/fletch/crest/slot"
)

type Card struct{ Title string }

func (c *Card) RenderSlots(t *slot.Track) slot.Rendered { return slot.Rendered{} }

func (c *Card) Mount(x *otherpkg.Ctx) error { return nil }
`

const renamedLiveGo = `package pages

import flive "github.com/fletchhq/fletch/live"

type Panel struct{ Open bool }

func (p *Panel) Mount(c *flive.Ctx) error { return nil }
`

func TestStatePlanMountNeedsTheLiveCtx(t *testing.T) {
	dir := stateApp(t)
	put(t, dir, "pages/card.go", otherCtxGo)
	put(t, dir, "pages/panel.go", renamedLiveGo)

	plan, code, _ := statePlan(t, dir)
	if code != 0 {
		t.Fatalf("default: code %d", code)
	}
	kinds := map[string]ax.StateKind{}
	for _, e := range plan.Components {
		kinds[e.Type] = e.Kind
	}
	if _, ok := kinds["Card"]; ok || kinds["Panel"] != ax.KindLive || kinds["Board"] != ax.KindLive {
		t.Fatalf("default kinds = %v", kinds)
	}

	plan, code, _ = statePlan(t, dir, "--all")
	if code != 0 {
		t.Fatalf("--all: code %d", code)
	}
	kinds = map[string]ax.StateKind{}
	for _, e := range plan.Components {
		kinds[e.Type] = e.Kind
	}
	if kinds["Card"] != ax.KindStatic || kinds["Panel"] != ax.KindLive {
		t.Fatalf("--all kinds = %v", kinds)
	}
}
