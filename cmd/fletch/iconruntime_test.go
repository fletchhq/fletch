package main

import (
	"strings"
	"testing"
)

const iconViewGo = `package views

type Nav struct {
	Items []NavItem
}

type NavItem struct {
	Icon   string
	Class  string
	Stroke float64
}

func (n Nav) ChevronSize() int { return 14 }
`

const iconViewCrest = `<nav>
  <f:icon name="check" stroke="1.75" />
  <f:icon name="check" size={n.ChevronSize()} class={"chev"} />
  {for _, it := range n.Items key it.Icon}
    <f:icon name={it.Icon} size={n.ChevronSize()} stroke={it.Stroke} class={it.Class} />
  {/for}
</nav>
`

const iconViewTest = `package views

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/fletchhq/fletch/elements/icon/iconset"
)

func TestIcons(t *testing.T) {
	iconset.Use(iconset.New(fstest.MapFS{
		"check.svg":      {Data: []byte(` + "`" + `<svg viewBox="0 0 24 24" stroke-width="2"><path d="M1 1"/></svg>` + "`" + `)},
		"lucide/bed.svg": {Data: []byte(` + "`" + `<svg viewBox="0 0 24 24"><path d="M2 2"/></svg>` + "`" + `)},
	}))
	var b strings.Builder
	n := Nav{Items: []NavItem{{Icon: "lucide:bed", Class: ` + "`" + `x" onclick="evil()` + "`" + `, Stroke: 2.5}}}
	if err := n.Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	got := b.String()
	for _, want := range []string{
		` + "`" + `<svg viewBox="0 0 24 24" width="20" height="20" stroke-width="1.75" aria-hidden="true" focusable="false"><path d="M1 1"/></svg>` + "`" + `,
		` + "`" + `<svg viewBox="0 0 24 24" stroke-width="2" width="14" height="14" class="chev" aria-hidden="true" focusable="false"><path d="M1 1"/></svg>` + "`" + `,
		` + "`" + `<svg viewBox="0 0 24 24" width="14" height="14" stroke-width="2.5" class="x&#34; onclick=&#34;evil()" aria-hidden="true" focusable="false"><path d="M2 2"/></svg>` + "`" + `,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in\n%s", want, got)
		}
	}
	err := Nav{Items: []NavItem{{Icon: "lucide:nope"}}}.Render(context.Background(), &b)
	if !errors.Is(err, iconset.ErrUnknownIcon) {
		t.Errorf("unknown dynamic icon: err = %v", err)
	}
}
`

func TestIconDynamicPropsBuildAndRender(t *testing.T) {
	newScaffoldApp(t)
	writeFiles(t, map[string]string{
		"assets/icons/check.svg": `<svg viewBox="0 0 24 24" stroke-width="2"><path d="M1 1"/></svg>`,
		"ui/views/nav.go":        iconViewGo,
		"ui/views/nav.crest":     iconViewCrest,
		"ui/views/nav_test.go":   iconViewTest,
	})
	if out, errOut, code := runCLI(t, "gen"); code != 0 {
		t.Fatalf("gen: exit %d %s %s", code, out, errOut)
	}
	if out := goIn(t, ".", "test", "-count=1", "./ui/views/"); !strings.Contains(out, "ok  \texample.com/demo/ui/views") {
		t.Fatalf("generated icon code did not build and render:\n%s", out)
	}
}
