package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCheckAuthDeepDiamond(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod": "module qa.invalid/app\n\ngo 1.27\n",
		"modules/items/inputs.go": `package items

import "context"

type Leaf struct{}

func (Leaf) Authorize(ctx context.Context) error { return ctx.Err() }

type Middle struct{ Leaf }

type Left struct{ Middle }

type Right struct{ *Middle }

type DeepDiamond struct {
	Left
	Right
	Q string ` + "`query:\"q\"`" + `
}

type Other struct{}

type OneSide struct {
	Left
	Other
	Q string ` + "`query:\"q\"`" + `
}
`,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("os.MkdirAll: %v", err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	tree, err := scanTree(".")
	if err != nil {
		t.Fatal(err)
	}
	var ambiguous []string
	for _, d := range checkAuth(tree) {
		if d.Code != "W0201" {
			continue
		}
		name := strings.Fields(d.Message)[1]
		if !strings.Contains(d.Message, "same depth") {
			t.Errorf("unexpected W0201 on %s: %s", name, d.Message)
			continue
		}
		ambiguous = append(ambiguous, name)
	}
	if want := []string{"DeepDiamond"}; !slices.Equal(ambiguous, want) {
		t.Errorf("ambiguous W0201 on %v, want %v", ambiguous, want)
	}
}
