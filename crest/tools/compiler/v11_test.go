package compiler

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const uiGo = `package ui

import (
	"context"
	"fmt"
	"io"

	"github.com/fletchhq/fletch/crest"
)

type Badge struct {
	Tone      string
	ID        string
	AriaLabel string
	Children  crest.Component
}

func (b Badge) Render(ctx context.Context, w io.Writer) error {
	fmt.Fprintf(w, "<b id=%q data-tone=%q aria-label=%q>", b.ID, b.Tone, b.AriaLabel)
	if b.Children != nil {
		if err := b.Children.Render(ctx, w); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "</b>")
	return err
}

type Card struct {
	Title, Body string
}

func (c *Card) Render(ctx context.Context, w io.Writer) error {
	_, err := fmt.Fprintf(w, "<section><h2>%s</h2><p>%s</p></section>", c.Title, c.Body)
	return err
}
`

const pageGo = `package views

import (
	kit "example.com/app/ui"
)

type Badge = kit.Badge

type Page struct {
	Tone    string
	Current string
	Busy    bool
	Card    kit.Card
	B       Badge
}

func (x Page) Unrelated() {}
`

const showCrest = `{type Page}
{receiver pg}
<main><kit.Badge tone={pg.Tone} id="b1" aria-label="hi">x</kit.Badge><Badge tone="ok" /><a aria-current?={pg.Current} data-x?={"y"} alt={""} aria-busy={pg.Busy} aria-hidden={true}>l</a><kit.Card {...pg.Card} title="Override" /><kit.Card {...pg.Card} /><Badge {...pg.B} id="z">kid {pg.Tone}</Badge></main>
`

const showTest = `package views

import (
	"bytes"
	"context"
	"regexp"
	"testing"

	"example.com/app/ui"
	"github.com/fletchhq/fletch/crest/slot"
)

var liveOnly = regexp.MustCompile(` + "`" + `<!--/?f\w*-->| data-f[\w-]*="[^"]*"` + "`" + `)

func TestShow(t *testing.T) {
	p := Page{Tone: "warn", Card: ui.Card{Title: "T", Body: "B"}, B: ui.Badge{Tone: "t", ID: "y"}}
	var out bytes.Buffer
	if err := p.Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	want := ` + "`" + `<main><b id="b1" data-tone="warn" aria-label="hi">x</b><b id="" data-tone="ok" aria-label=""></b><a data-x="y" alt="" aria-busy="false" aria-hidden="true">l</a><section><h2>Override</h2><p>B</p></section><section><h2>T</h2><p>B</p></section><b id="z" data-tone="t" aria-label="">kid warn</b></main>` + "`" + ` + "\n"
	if out.String() != want {
		t.Fatalf("got  %s\nwant %s", out.String(), want)
	}
	if p.Card.Title != "T" {
		t.Fatalf("spread changed the source struct: %+v", p.Card)
	}

	p.Current, p.Busy = "page", true
	out.Reset()
	if err := p.Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	var live bytes.Buffer
	r := p.RenderSlots(nil)
	slot.WriteHTML(&live, &r)
	html := out.String()
	if !bytes.Contains(out.Bytes(), []byte(` + "`" + `<a aria-current="page" data-x="y" alt="" aria-busy="true" aria-hidden="true">` + "`" + `)) {
		t.Fatalf("plain: %s", html)
	}
	if got := liveOnly.ReplaceAllString(live.String(), ""); got != html {
		t.Fatalf("live differs from plain:\n%s\n%s", got, html)
	}
}
`

// TestCrossPackageComponentsDirectivesAndAttrs builds and runs a view that
// uses a qualified component through a named import, an aliased component,
// {type} and {receiver}, optional and aria attributes, and {...} spreads.
func TestCrossPackageComponentsDirectivesAndAttrs(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"ui/ui.go":            uiGo,
		"views/views.go":      pageGo,
		"views/show.crest":    showCrest,
		"views/views_test.go": showTest,
	})
	diags, err := New().Generate(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(diags) {
		t.Fatalf("Generate: %v %+v", err, diags)
	}
	code, err := os.ReadFile(filepath.Join(mod, "views", "show_crest.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`kit "example.com/app/ui"`,
		"// Template receiver: pg, set by {receiver pg} in show.crest.",
		"func (pg Page) Render(",
		"&kit.Badge{Tone: pg.Tone, ID: \"b1\", AriaLabel: \"hi\"",
	} {
		if !strings.Contains(string(code), want) {
			t.Errorf("generated code lacks %q:\n%s", want, code)
		}
	}
	goCmd(t, mod, "test", "-count=1", "./...")
}

func TestReceiverDocWithoutDirective(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/views.go":    "package views\n\ntype Login struct{ Email string }\n\ntype Reset struct{ Email string }\n\nfunc (p Reset) Action() {}\n",
		"views/login.crest": "<p>{l.Email}</p>",
		"views/reset.crest": "<p>{p.Email}</p>",
	})
	outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range outs {
		if HasErrors(o.Diagnostics) {
			t.Fatalf("%s: %+v", o.Source, o.Diagnostics)
		}
	}
	if s := string(outs[0].Code); !strings.Contains(s, "// Template receiver: l, the lower-case initial of Login") {
		t.Errorf("login header:\n%.400s", s)
	}
	if s := string(outs[1].Code); !strings.Contains(s, "// Template receiver: p, the receiver name of the first method of Reset.") {
		t.Errorf("reset header:\n%.400s", s)
	}
}

func TestV11Diagnostics(t *testing.T) {
	files := map[string]string{
		"ui/ui.go":       uiGo,
		"views/views.go": pageGo,
	}
	for _, tc := range []struct {
		name, file, src, code, msg string
	}{
		{"misspelled prop through alias", "show.crest", "{type Page}\n<Badge tone=\"x\" nope=\"y\" />", "W0308",
			"prop nope: Nope is not a field of Badge; fields: Tone, ID, AriaLabel, Children"},
		{"misspelled prop on qualified tag", "show.crest", "{type Page}\n<kit.Card titel=\"x\" />", "W0308",
			"prop titel: Titel is not a field of kit.Card; fields: Title, Body"},
		{"qualifier not imported", "show.crest", "{type Page}\n<web.Card />", "W0308",
			"no Go file of package views imports a package named web"},
		{"no such type in package", "show.crest", "{type Page}\n<kit.Nope />", "W0308",
			"package ui (example.com/app/ui) has no type Nope; exported struct types: Badge, Card"},
		{"file name without type", "show.crest", "<p></p>", "W0307",
			"show.crest needs a Go type Show in the same package; exported struct types in package views: Page. Declare Show, or bind another type with {type Page} at the top of show.crest"},
		{"type directive without type", "show.crest", "{type Nope}\n<p></p>", "W0307",
			"{type Nope} in show.crest names no Go type of the package; exported struct types in package views: Page"},
		{"reserved receiver", "page.crest", "{receiver ctx}\n<p></p>", "W0307", "{receiver ctx}: ctx is used by generated code"},
		{"directive after markup", "page.crest", "<p></p>\n{type Page}", "W0307", "{type Page} must come before any markup"},
		{"f:img without plugin", "page.crest", `<f:img src="a.jpg" alt="" />`, "W0344",
			"<f:img> is not a registered element, so it would render as literal <f:img> markup; register img.Element() from github.com/fletchhq/fletch/elements/img in fletch.plugins.go"},
		{"unknown f: tag", "page.crest", `<f:thing></f:thing>`, "W0344", "the f: namespace is for element plugins"},
		{"spread on an HTML element", "page.crest", `<div {...p.Card}></div>`, "W0306", "<div> is not a component"},
		{"optional prop", "page.crest", `<Badge tone?={p.Tone} />`, "W0306", "prop tone?= is not supported"},
		{"optional class", "page.crest", `<p class?={p.Tone}></p>`, "W0306", "class?= is not supported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := map[string]string{"views/" + tc.file: tc.src}
			for k, v := range files {
				fs[k] = v
			}
			mod := writeModule(t, fs)
			outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
			if err != nil {
				t.Fatal(err)
			}
			d := findDiag(outs[0].Diagnostics, tc.code)
			if d == nil || !strings.Contains(d.Message, tc.msg) || d.Severity != "error" {
				t.Fatalf("want %s %q, got %+v", tc.code, tc.msg, outs[0].Diagnostics)
			}
			if len(outs[0].Code) > 0 {
				t.Fatalf("code generated despite errors")
			}
		})
	}
}

func TestTwoTemplatesOneType(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/views.go":   "package views\n\ntype Page struct{}\n",
		"views/page.crest": "<p></p>",
		"views/show.crest": "{type Page}\n<p></p>",
	})
	outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	if d := findDiag(outs[1].Diagnostics, "W0307"); d == nil || !strings.Contains(d.Message, "page.crest and show.crest both render Go type Page") {
		t.Fatalf("got %+v", outs[1].Diagnostics)
	}
}

func TestPropFieldMapping(t *testing.T) {
	ti := &typeInfo{fields: []fieldInfo{{name: "ID"}, {name: "ImageURL"}, {name: "AriaLabel"}, {name: "MaxWidth"}, {name: "CSRFToken"}, {name: "Title"}}}
	for attr, want := range map[string]string{
		"id": "ID", "image-url": "ImageURL", "aria-label": "AriaLabel", "max-width": "MaxWidth",
		"csrf-token": "CSRFToken", "csrf_token": "CSRFToken", "title": "Title", "ID": "ID",
	} {
		if got, _ := propField(ti, attr); got != want {
			t.Errorf("propField(%q) = %q, want %q", attr, got, want)
		}
	}
	if got, _ := propField(ti, "nope"); got != "" {
		t.Errorf("propField(nope) = %q", got)
	}
	if _, hits := propField(&typeInfo{fields: []fieldInfo{{name: "Id"}, {name: "I_D"}}}, "i-d"); len(hits) != 2 {
		t.Errorf("ambiguous match: %v", hits)
	}
	for attr, want := range map[string]string{
		"id": "ID", "url": "URL", "html": "HTML", "csrf": "CSRF", "http": "HTTP", "json": "JSON", "api": "API",
		"svg": "SVG", "css": "CSS", "uri": "URI", "uuid": "UUID", "ip": "IP", "aria-label": "AriaLabel",
		"max-width": "MaxWidth", "image-url": "ImageURL",
	} {
		if got, _ := propField(nil, attr); got != want {
			t.Errorf("propField(nil, %q) = %q, want %q", attr, got, want)
		}
	}
}

// One import path under two names in two Go files must compile to a single
// import used by every qualified tag.
func TestSamePackageImportedUnderTwoNames(t *testing.T) {
	for name, aImport := range map[string]string{
		"named":   `ui "example.com/app/ui"`,
		"unnamed": `"example.com/app/ui"`,
	} {
		t.Run(name, func(t *testing.T) {
			mod := writeModule(t, map[string]string{
				"ui/ui.go":         uiGo,
				"views/a.go":       "package views\n\nimport " + aImport + "\n\nvar _ ui.Badge\n\ntype Page struct{ Tone string }\n",
				"views/b.go":       "package views\n\nimport kit \"example.com/app/ui\"\n\nvar _ kit.Card\n",
				"views/page.crest": "<ui.Badge tone={p.Tone}>a</ui.Badge><kit.Badge tone=\"x\">b</kit.Badge><kit.Card title=\"t\" />",
			})
			diags, err := New().Generate(context.Background(), filepath.Join(mod, "views"))
			if err != nil || HasErrors(diags) {
				t.Fatalf("Generate: %v %+v", err, diags)
			}
			goCmd(t, mod, "build", "./...")
		})
	}
}
