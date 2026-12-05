package compiler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckMapsGoErrorsToTemplate(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=mod")
	mod := writeModule(t, map[string]string{
		"views/board.go":    "package views\n\ntype Task struct{ Title string }\n\ntype Board struct{ Tasks []Task }\n",
		"views/board.crest": "<ul>\n  {for _, t := range b.Tasks key t.Title}\n    <li>{t.Complete}</li>\n  {/for}\n</ul>\n",
		"views/ok.go":       "package views\n\ntype Ok struct{ Name string }\n",
		"views/ok.crest":    "<p>{o.Name}</p>\n",
	})
	dir := filepath.Join(mod, "views")
	diags, err := New().Check(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(diags) != 1 {
		t.Fatalf("diags = %+v", diags)
	}
	d := diags[0]
	if d.Code != "GO" || filepath.Base(d.File) != "board.crest" || d.Line != 3 || d.Col != 10 || !strings.Contains(d.Message, "t.Complete undefined") {
		t.Fatalf("diag = %+v", d)
	}
	if _, err := os.Stat(filepath.Join(dir, "board_crest.go")); !os.IsNotExist(err) {
		t.Fatalf("Check wrote generated code: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "board.crest"), []byte("<ul>{for _, t := range b.Tasks key t.Title}<li>{t.Title}</li>{/for}</ul>\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	if diags, err := New().Check(context.Background(), dir); err != nil || len(diags) != 0 {
		t.Fatalf("clean package: %v %+v", err, diags)
	}
}
