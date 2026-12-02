package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ax"
)

func componentsApp(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	put(t, dir, "go.mod", "module example.com/app\n\ngo 1.27\n")
	put(t, dir, "pages/board.go", boardGo)
	put(t, dir, "pages/board.crest", boardCrest)
	put(t, dir, "ui/badge.go", `package ui

import "github.com/fletchhq/fletch/crest/slot"

// Badge is a small label.
type Badge struct {
	// Label is the text shown.
	Label string `+"`json:\"label\"`"+`
	Tone  string
	hidden int
	Attrs map[string]string
}

func (b *Badge) RenderSlots(t *slot.Track) slot.Rendered { return slot.Rendered{} }
`)
	put(t, dir, "ui/badge.crest", "<span class=\"badge\">{b.Label}</span>\n")
	put(t, dir, "pages/aliases.go", "package pages\n\nimport \"example.com/app/ui\"\n\ntype Badge = ui.Badge\n\ntype Outside = struct{ N int }\n")
	put(t, dir, "pages/plain.go", "package pages\n\ntype Plain struct{ N int }\n")
}

func TestInspectComponentsPropsDirectAndAliased(t *testing.T) {
	componentsApp(t)
	out, errOut, code := runCLI(t, "inspect", "components", "--props", "--json")
	if code != 0 {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	var comps []ax.ComponentDetail
	if err := json.Unmarshal([]byte(out), &comps); err != nil {
		t.Fatal(err)
	}
	byKey := map[string]ax.ComponentDetail{}
	for _, c := range comps {
		byKey[c.Package+"."+c.Name] = c
	}
	if len(comps) != 3 {
		t.Fatalf("want Board, ui.Badge, and the pages.Badge alias, got %s", out)
	}

	board := byKey["example.com/app/pages.Board"]
	if board.Kind != "live" || board.Template != "pages/board.crest" || board.File != "pages/board.go" || board.AliasOf != "" {
		t.Fatalf("Board = %+v", board)
	}
	if len(board.Props) != 2 || board.Props[0].Name != "Items" || board.Props[0].Type != "[]string" || board.Props[0].Doc != "Items are shown." || board.Props[0].Tag != `json:"items"` || board.Props[1].Type != "live.Local[bool]" {
		t.Fatalf("Board props = %+v", board.Props)
	}

	badge := byKey["example.com/app/ui.Badge"]
	if badge.Kind != "static" || badge.Template != "ui/badge.crest" {
		t.Fatalf("ui.Badge = %+v", badge)
	}
	alias := byKey["example.com/app/pages.Badge"]
	if alias.AliasOf != "example.com/app/ui.Badge" || alias.Template != "ui/badge.crest" || alias.Kind != "static" {
		t.Fatalf("alias = %+v", alias)
	}
	for _, c := range []ax.ComponentDetail{badge, alias} {
		if len(c.Props) != 3 || c.Props[0].Name != "Label" || c.Props[1].Name != "Tone" || c.Props[2].Type != "map[string]string" {
			t.Fatalf("%s props (exported only, in order) = %+v", c.Package, c.Props)
		}
	}
}

func TestInspectComponentsPropsText(t *testing.T) {
	componentsApp(t)
	out, errOut, code := runCLI(t, "inspect", "components", "--props")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	for _, want := range []string{"Board", "pages/board.crest", "    Items", "[]string", "(= example.com/app/ui.Badge)", "    Label"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Plain") || strings.Contains(out, "hidden") {
		t.Errorf("a non-component or an unexported field leaked:\n%s", out)
	}
}
