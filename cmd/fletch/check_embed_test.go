package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCheckAuthFollowsEmbeddedTypes(t *testing.T) {
	dir := t.TempDir()
	for name, src := range map[string]string{
		"go.mod": "module example.com/app\n\ngo 1.27\n",
		"web/auth.go": `package web

import "context"

type SignedIn struct{}

func (SignedIn) Authorize(ctx context.Context) error { return need(ctx) }

func need(ctx context.Context) error { return ctx.Err() }

type ContactFields struct {
	First string ` + "`form:\"first\"`" + `
}
`,
		"root.go": `package main

import "context"

type Staff struct{}

func (*Staff) Authorize(ctx context.Context) error { return ctx.Err() }
`,
		"modules/contacts/inputs.go": `package contacts

import (
	"context"

	app "example.com/app"
	"example.com/app/web"
	"example.com/other/ext"
	"github.com/fletchhq/fletch/router"
)

type signedIn struct{}

func (signedIn) Authorize(ctx context.Context) error { return ctx.Err() }

type Edit struct {
	web.SignedIn
	web.ContactFields
	ID int64 ` + "`path:\"id\"`" + `
}

type Local struct {
	signedIn
	Walkthrough bool ` + "`query:\"walkthrough\"`" + `
}

type wrapper struct{ *web.SignedIn }

type Deep struct {
	wrapper
	Q string ` + "`query:\"q\"`" + `
}

type open struct{ router.Public }

type Pub struct {
	open
	Q string ` + "`query:\"q\"`" + `
}

type Admin struct {
	app.Staff
	Q string ` + "`query:\"q\"`" + `
}

type Bare struct {
	web.ContactFields
}

type Ext struct {
	ext.SignedIn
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
	var flagged []string
	for _, d := range checkAuth(tree) {
		if d.Code == "W0201" {
			flagged = append(flagged, strings.Fields(d.Message)[1])
		}
	}
	slices.Sort(flagged)
	if want := []string{"Bare", "Ext"}; !slices.Equal(flagged, want) {
		t.Fatalf("W0201 on %v, want %v", flagged, want)
	}
}
