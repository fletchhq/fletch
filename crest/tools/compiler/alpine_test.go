package compiler

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

const menuGo = `package views

import "github.com/fletchhq/fletch/crest/slot"

type Menu struct {
	Label  string
	Active bool
	Items  []string
	Open   slot.Local[bool]
	Count  slot.Shared[int]
}

func (m *Menu) Toggle(ctx context.Context) error { m.Active = !m.Active; return nil }
`

// menuCrest mixes Alpine directives with Crest interpolation, class:, and
// on: on the same elements.
const menuCrest = `<nav x-data="{ open: false, items: [{ id: 1 }], label: 'Menu' }" class="menu" :class="{ 'is-open': open }" class:active={m.Active} @click.outside="open = false" x-on:keydown.escape.window="open = false" x-cloak>
  <button type="button" x-on:click.prevent="open = !open && count > 0" on:click={m.Toggle} :aria-expanded="open ? 'true' : 'false'">{m.Label}</button>
  <ul x-show="open" x-transition:enter="transition ease-out duration-100" x-transition:enter-start="opacity-0 scale-95" x-ref="list">{for _, it := range m.Items key it}<li x-text="'#' + $el.dataset.id" data-id={it}>{it}</li>{/for}</ul>
  <p x-data='{ msg: "hi {there}" }' x-text="msg + '!'"></p>
  <template x-if="open"><span x-text="label"></span></template>
</nav>
`

const menuTest = `package views

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
)

var liveOnly = regexp.MustCompile(` + "`" + `<!--/?f\w*-->| data-f[\w-]*="[^"]*"` + "`" + `)

func TestAlpineAttributesPassThrough(t *testing.T) {
	m := &Menu{Label: "Go <home>", Items: []string{"a", "b"}}
	var out bytes.Buffer
	if err := m.Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	for _, want := range []string{
		` + "`" + `<nav x-data="{ open: false, items: [{ id: 1 }], label: &#39;Menu&#39; }" :class="{ &#39;is-open&#39;: open }" @click.outside="open = false" x-on:keydown.escape.window="open = false" x-cloak class="menu">` + "`" + `,
		` + "`" + `x-on:click.prevent="open = !open &amp;&amp; count &gt; 0"` + "`" + `,
		` + "`" + `:aria-expanded="open ? &#39;true&#39; : &#39;false&#39;">Go &lt;home&gt;</button>` + "`" + `,
		` + "`" + `<ul x-show="open" x-transition:enter="transition ease-out duration-100" x-transition:enter-start="opacity-0 scale-95" x-ref="list">` + "`" + `,
		` + "`" + `<li x-text="&#39;#&#39; + $el.dataset.id" data-id="a">a</li><li x-text="&#39;#&#39; + $el.dataset.id" data-id="b">b</li>` + "`" + `,
		` + "`" + `<p x-data="{ msg: &#34;hi {there}&#34; }" x-text="msg + &#39;!&#39;"></p>` + "`" + `,
		` + "`" + `<template x-if="open"><span x-text="label"></span></template>` + "`" + `,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s in\n%s", want, html)
		}
	}

	m.Active = true
	var live bytes.Buffer
	r := m.RenderSlots(nil)
	slot.WriteHTML(&live, &r)
	out.Reset()
	m.Render(context.Background(), &out)
	if got := liveOnly.ReplaceAllString(live.String(), ""); got != out.String() {
		t.Errorf("Live HTML differs from Render once anchors are removed:\n%s\n---\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), ` + "`" + `x-cloak class="menu active">` + "`" + `) || !strings.Contains(live.String(), ` + "`" + `data-f-click=` + "`" + `) {
		t.Errorf("class: or on:click lost beside Alpine attributes:\n%s", live.String())
	}
}

func TestSignalNames(t *testing.T) {
	var m Menu
	if got := strings.Join(m.CrestSignalNames(), ","); got != "Open,Count" {
		t.Fatalf("CrestSignalNames = %s", got)
	}
	var _ slot.SignalNamer = &m
}
`

// TestAlpineAttributesBuildAndRun compiles a template full of Alpine
// directives (x-data with object literals, @click.outside, :class,
// x-on:click.prevent, x-transition:enter, a single-quoted x-data with
// braces) and runs go test on the generated package:
// quoted values stay static, never Crest expressions, and come out as valid
// escaped HTML attributes.
func TestAlpineAttributesBuildAndRun(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/menu.go":      strings.Replace(menuGo, `import "github.com/fletchhq/fletch/crest/slot"`, "import (\n\t\"context\"\n\n\t\"github.com/fletchhq/fletch/crest/slot\"\n)", 1),
		"views/menu.crest":   menuCrest,
		"views/menu_test.go": menuTest,
	})
	diags, err := New().Generate(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(diags) {
		t.Fatalf("Generate: %v %+v", err, diags)
	}
	out := goCmd(t, mod, "test", "-count=1", "./...")
	if !strings.Contains(out, "ok  \texample.com/app/views") {
		t.Fatalf("go test output:\n%s", out)
	}
}

// TestDynamicAlpineDirectiveIsRejected: Alpine evaluates x-, @, and :
// attribute values as JavaScript, so a Go value there would be script
// injection, and the Live runtime cannot set an @ attribute name.
func TestDynamicAlpineDirectiveIsRejected(t *testing.T) {
	goSrc := "package views\n\ntype Page struct{ JS, Cls string }\n"
	for _, attr := range []string{`x-data={p.JS}`, `@click={p.JS}`, `:class={p.JS}`, `x-on:click.prevent={p.JS}`, `x-bind:href={p.JS}`, `x-init={p.JS}`} {
		diags := compileOne(t, goSrc, "page.crest", "<div "+attr+"></div>\n")
		d := findDiag(diags, "W0313")
		if d == nil || !strings.Contains(d.Message, "JavaScript") {
			t.Errorf("%s: diagnostics %+v", attr, diags)
		}
	}
	for _, attr := range []string{`x-transition:enter={p.Cls}`, `x-ref={p.Cls}`, `data-x={p.JS}`, `aria-label={p.JS}`} {
		if diags := compileOne(t, goSrc, "page.crest", "<div "+attr+"></div>\n"); HasErrors(diags) {
			t.Errorf("%s rejected: %+v", attr, diags)
		}
	}
}
