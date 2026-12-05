package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCheckAuthPackageNameAndAmbiguousAuthorize(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod": "module qa.invalid/app\n\ngo 1.27\n",
		"helpers/helpers.go": `package differentname

import "context"

type Auth struct{}

func (Auth) Authorize(ctx context.Context) error { return ctx.Err() }

type Fields struct {
	Name string ` + "`form:\"name\"`" + `
}
`,
		"modules/items/inputs.go": `package items

import (
	"context"

	"qa.invalid/app/helpers"
	"github.com/fletchhq/fletch/router"
)

type Good struct {
	differentname.Auth
	differentname.Fields
}

type FieldsOnly struct {
	differentname.Fields
}

type A struct{}

func (A) Authorize(ctx context.Context) error { return ctx.Err() }

type B struct{}

func (*B) Authorize(ctx context.Context) error { return ctx.Err() }

type Ambiguous struct {
	A
	B
	Q string ` + "`query:\"q\"`" + `
}

type wrapB struct{ B }

type Shallowest struct {
	A
	wrapB
	Q string ` + "`query:\"q\"`" + `
}

type Override struct {
	A
	B
	Q string ` + "`query:\"q\"`" + `
}

func (Override) Authorize(ctx context.Context) error { return ctx.Err() }

type wrapA1 struct{ A }

type wrapA2 struct{ *A }

type Diamond struct {
	wrapA1
	wrapA2
	Q string ` + "`query:\"q\"`" + `
}

type PublicAndA struct {
	router.Public
	A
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
	var flagged, ambiguous []string
	for _, d := range checkAuth(tree) {
		if d.Code != "W0201" {
			continue
		}
		name := strings.Fields(d.Message)[1]
		flagged = append(flagged, name)
		if strings.Contains(d.Message, "same depth") {
			ambiguous = append(ambiguous, name)
		}
	}
	slices.Sort(flagged)
	slices.Sort(ambiguous)
	if want := []string{"Ambiguous", "Diamond", "FieldsOnly", "PublicAndA"}; !slices.Equal(flagged, want) {
		t.Errorf("W0201 on %v, want %v", flagged, want)
	}
	if want := []string{"Ambiguous", "Diamond", "PublicAndA"}; !slices.Equal(ambiguous, want) {
		t.Errorf("ambiguous W0201 on %v, want %v", ambiguous, want)
	}
}
