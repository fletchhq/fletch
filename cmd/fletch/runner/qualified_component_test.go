package runner

import (
	"os"
	"strings"
	"testing"
)

func TestCheckAndGenQualifiedComponentTags(t *testing.T) {
	t.Chdir(t.TempDir())
	writeFiles(t, map[string]string{
		"go.mod":                         "module example.com/app\n\ngo 1.27\n",
		"ui/components/badge.go":         "package components\n\ntype Badge struct{ Tone, Label string }\n",
		"modules/home/views/views.go":    "package views\n\nimport ui \"example.com/app/ui/components\"\n\nvar _ ui.Badge\n\ntype Index struct{ N string }\n",
		"modules/home/views/index.crest": "<p><ui.Badge tone=\"ok\" lable=\"x\" /></p>\n",
	})
	w0308 := codes(checkDiags(t), "W0308")
	if len(w0308) != 1 || w0308[0].File != "modules/home/views/index.crest" || w0308[0].Line != 1 ||
		!strings.Contains(w0308[0].Message, "Lable is not a field of ui.Badge; fields: Tone, Label") {
		t.Fatalf("want one W0308 for the misspelled prop, got %+v", w0308)
	}

	writeFiles(t, map[string]string{"modules/home/views/index.crest": "<p><ui.Badge tone=\"ok\" label={i.N} /></p>\n"})
	if diags := checkDiags(t); len(diags) != 0 {
		t.Fatalf("check of the fixed template: %+v", diags)
	}
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	code, err := os.ReadFile("modules/home/views/index_crest.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`ui "example.com/app/ui/components"`, `&ui.Badge{Tone: "ok", Label: i.N}`} {
		if !strings.Contains(string(code), want) {
			t.Errorf("generated code lacks %s:\n%s", want, code)
		}
	}
}
