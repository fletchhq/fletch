package main

import (
	"os"
	"testing"
)

const aiToolSrc = `package main

import (
	"context"

	"github.com/fletchhq/aikit"
)

type noteIn struct {
	Body string ` + "`json:\"body\" validate:\"min=1\"`" + `
}

type typedIn struct {
	N int ` + "`json:\"n\" validate:\"min=1\"`" + `
}

type requestIn struct {
	Body string ` + "`form:\"body\" validate:\"min=1\"`" + `
}

var tools = []aikit.Tool{
	aikit.NewTool("add", "", func(ctx context.Context, in noteIn) (bool, error) { return true, nil }),
	aikit.NewTool[typedIn, bool]("typed", "", typed),
}

func typed(ctx context.Context, in typedIn) (bool, error) { return true, nil }
`

func TestCheckAuthSkipsAIToolInputs(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/tools.go", []byte(aiToolSrc), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	var lines []int
	for _, d := range checkAuth(tree) {
		if d.Code == "W0201" {
			lines = append(lines, d.Line)
		}
	}
	if len(lines) != 1 || lines[0] != 17 {
		t.Errorf("W0201 lines = %v, want only requestIn on line 17", lines)
	}
}
