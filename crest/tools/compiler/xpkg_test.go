package compiler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const panelGo = `package components

import "github.com/fletchhq/fletch/crest"

type Panel struct {
	Title    string
	Header   crest.Component
	Children crest.Component
}
`

const panelCrest = `<article class="panel"><header><slot name="header"><h2>{p.Title}</h2></slot></header><div class="body"><slot /></div></article>`

const xpkgViewsGo = `package views

import (
	"context"

	ui "example.com/app/ui/components"
)

var _ ui.Panel

type Page struct {
	Name  string
	Count int
}

func (p *Page) Bump(ctx context.Context) error { p.Count++; return nil }
`

const xpkgPageCrest = `<main>
  <ui.Panel title="Board"><slot:header><h2 on:click={p.Bump}>Hi {p.Name}</h2></slot:header><p>{p.Count}</p></ui.Panel>
  <ui.Panel title="Empty" />
  <my-element data-x="1"></my-element><svg viewBox="0 0 1 1"><path d="M0 0"></path></svg>
</main>
`

const xpkgViewsTest = `package views

import (
	"bytes"
	"context"
	"regexp"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
)

var liveOnly = regexp.MustCompile(` + "`" + `<!--/?f\w*-->| data-f[\w-]*="[^"]*"` + "`" + `)

func TestPage(t *testing.T) {
	p := &Page{Name: "Ann", Count: 2}
	var out bytes.Buffer
	if err := p.Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	want := ` + "`" + `<main>
  <article class="panel"><header><h2>Hi Ann</h2></header><div class="body"><p>2</p></div></article>
  <article class="panel"><header><h2>Empty</h2></header><div class="body"></div></article>
  <my-element data-x="1"></my-element><svg viewBox="0 0 1 1"><path d="M0 0"></path></svg>
</main>
` + "`" + `
	if out.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", out.String(), want)
	}

	var live bytes.Buffer
	r := p.RenderSlots(nil)
	slot.WriteHTML(&live, &r)
	if got := liveOnly.ReplaceAllString(live.String(), ""); got != want {
		t.Fatalf("live differs from plain:\n%s\n---\n%s", got, want)
	}
	if len(r.Handlers) != 1 {
		t.Fatalf("handlers: %d", len(r.Handlers))
	}
	for _, h := range r.Handlers {
		if err := h(context.Background()); err != nil || p.Count != 3 {
			t.Fatalf("Bump: %v count=%d", err, p.Count)
		}
	}
}
`

const xpkgAdminGo = `package admin

import _ "example.com/app/ui/components"

type Home struct{ Who string }
`

const xpkgAdminTest = `package admin

import (
	"bytes"
	"context"
	"testing"
)

func TestHome(t *testing.T) {
	var out bytes.Buffer
	if err := (Home{Who: "x"}).Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	want := ` + "`" + `<article class="panel"><header><h2>Admin</h2></header><div class="body">hi x</div></article>` + "`" + `
	if out.String() != want {
		t.Fatalf("got  %s\nwant %s", out.String(), want)
	}
}
`

func xpkgModule(t *testing.T, extra map[string]string) string {
	t.Helper()
	files := map[string]string{
		"ui/components/components.go": panelGo,
		"ui/components/panel.crest":   panelCrest,
		"views/views.go":              xpkgViewsGo,
		"admin/admin.go":              xpkgAdminGo,
	}
	for k, v := range extra {
		files[k] = v
	}
	return writeModule(t, files)
}

// A qualified tag naming a Crest template of another package takes named
// slots, children, and handlers in both Render and RenderSlots, through a
// named import and through a blank import.
func TestQualifiedTemplateComponent(t *testing.T) {
	mod := xpkgModule(t, map[string]string{
		"views/page.crest":    xpkgPageCrest,
		"views/views_test.go": xpkgViewsTest,
		"admin/home.crest":    `<components.Panel title="Admin">hi {h.Who}</components.Panel>`,
		"admin/admin_test.go": xpkgAdminTest,
	})
	for _, dir := range []string{"ui/components", "views", "admin"} {
		diags, err := New().Generate(context.Background(), filepath.Join(mod, dir))
		if err != nil || HasErrors(diags) {
			t.Fatalf("Generate %s: %v %+v", dir, err, diags)
		}
	}
	code, err := os.ReadFile(filepath.Join(mod, "admin", "home_crest.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"example.com/app/ui/components"`, "&components.Panel{Title: \"Admin\""} {
		if !strings.Contains(string(code), want) {
			t.Errorf("admin code lacks %q:\n%s", want, code)
		}
	}
	goCmd(t, mod, "test", "-count=1", "./...")
}

func TestQualifiedTagDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, src, msg string
	}{
		{"unknown named slot", `<ui.Panel><slot:footer>x</slot:footer></ui.Panel>`,
			"slot footer: Footer is not a field of ui.Panel; fields: Title, Header, Children"},
		{"unknown prop", `<ui.Panel titel="x" />`,
			"prop titel: Titel is not a field of ui.Panel; fields: Title, Header, Children"},
		{"unexported name", `<ui.panel title="x" />`,
			"<ui.panel>: panel is not exported, so it is not a component; write <ui.Panel>"},
		{"unknown type", `<ui.Pannel />`,
			"package components (example.com/app/ui/components) has no type Pannel; exported struct types: Panel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mod := xpkgModule(t, map[string]string{"views/page.crest": tc.src})
			outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
			if err != nil {
				t.Fatal(err)
			}
			d := findDiag(outs[0].Diagnostics, "W0308")
			if d == nil || !strings.Contains(d.Message, tc.msg) || d.Severity != "error" {
				t.Fatalf("want W0308 %q, got %+v", tc.msg, outs[0].Diagnostics)
			}
		})
	}
}

func TestIsComponentTag(t *testing.T) {
	for tag, want := range map[string]bool{
		"Card": true, "ui.Card": true, "components.Badge": true,
		"div": false, "svg": false, "foreignObject": false, "my-element": false, "my-el.x": false,
		"f:img": false, "slot:header": false, "ui.card": false, "UI.badge": false, "UI.Badge": true, "ui.": false, ".Card": false, "a.b.C": false,
	} {
		if got := isComponentTag(tag); got != want {
			t.Errorf("isComponentTag(%q) = %v, want %v", tag, got, want)
		}
	}
}

func TestUppercaseAliasUnexportedTag(t *testing.T) {
	mod := xpkgModule(t, map[string]string{
		"views/page.crest": `<UI.badge title="x" />`,
		"views/alias.go":   "package views\n\nimport UI \"example.com/app/ui/components\"\n\nvar _ = UI.Panel{}\n",
	})
	dir := filepath.Join(mod, "views")
	outs, err := New().CompileDir(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	d := findDiag(outs[0].Diagnostics, "W0308")
	want := "<UI.badge>: badge is not exported, so it is not a component; write <UI.Badge>"
	if d == nil || !strings.Contains(d.Message, want) || d.Severity != "error" {
		t.Fatalf("want W0308 %q, got %+v", want, outs[0].Diagnostics)
	}
	diags, err := New().Generate(context.Background(), dir)
	if err == nil && !HasErrors(diags) {
		t.Fatalf("Generate succeeded: %+v", diags)
	}
	if code, rerr := os.ReadFile(filepath.Join(dir, "page_crest.go")); rerr == nil && strings.Contains(string(code), "UI.badge{") {
		t.Fatalf("emitted &UI.badge{}:\n%s", code)
	}
}
