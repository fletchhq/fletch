package compiler

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

const noteGo = `package views

import "github.com/fletchhq/fletch/crest/slot"

type Note struct {
	Link  string
	Draft slot.Local[string]
}
`

const noteCrest = `<form><textarea name="body" bind:value={$draft}></textarea><a href={n.Link}>open</a><img src={n.Link}></form>`

const noteTest = `package views

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
)

var liveOnly = regexp.MustCompile(` + "`" + `<!--/?f\w*-->| data-f[\w-]*="[^"]*"` + "`" + `)

func note() *Note {
	n := &Note{Link: " javascript:alert(1)"}
	n.Draft.Set("a <b> & c")
	return n
}

func TestTextareaHasNoAnchors(t *testing.T) {
	var live bytes.Buffer
	r := note().RenderSlots(nil)
	slot.WriteHTML(&live, &r)
	html := live.String()
	ta := regexp.MustCompile(` + "`" + `<textarea([^>]*)>([^<]*)</textarea>` + "`" + `).FindStringSubmatch(html)
	if ta == nil {
		t.Fatalf("textarea content is not plain text:\n%s", html)
	}
	if ta[2] != "\na &lt;b&gt; &amp; c" || !regexp.MustCompile(` + "`" + `data-fa="\d+:value"` + "`" + `).MatchString(ta[1]) {
		t.Fatalf("textarea = %q", ta[0])
	}

	var plain bytes.Buffer
	note().Render(context.Background(), &plain)
	if got := liveOnly.ReplaceAllString(html, ""); got != plain.String() {
		t.Fatalf("live and plain differ:\n%s\n%s", got, plain.String())
	}
}

func TestTextareaKeepsLeadingNewline(t *testing.T) {
	n := note()
	n.Draft.Set("\nfirst")
	var plain, live bytes.Buffer
	n.Render(context.Background(), &plain)
	r := n.RenderSlots(nil)
	slot.WriteHTML(&live, &r)
	for _, html := range []string{plain.String(), live.String()} {
		if !regexp.MustCompile(` + "`" + `<textarea[^>]*>\n\nfirst</textarea>` + "`" + `).MatchString(html) {
			t.Fatalf("the parser would drop the value's leading newline:\n%s", html)
		}
	}
	found := false
	for _, v := range r.Dynamic {
		if s, ok := v.(string); ok && strings.HasSuffix(s, "first") {
			found = s == "\nfirst"
			if !found {
				t.Fatalf("Live patches set the value to %q, want %q", s, "\nfirst")
			}
		}
	}
	if !found {
		t.Fatalf("no value slot in %#v", r.Dynamic)
	}
}

func TestUnsafeURLsAreNeutralized(t *testing.T) {
	var plain, live bytes.Buffer
	note().Render(context.Background(), &plain)
	r := note().RenderSlots(nil)
	slot.WriteHTML(&live, &r)
	for _, html := range []string{plain.String(), live.String()} {
		if strings.Contains(html, "javascript") || strings.Count(html, slot.UnsafeURL) != 2 {
			t.Fatalf("unsafe URL rendered:\n%s", html)
		}
	}
}
`

func TestTextareaAndURLSafety(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/note.go":      noteGo,
		"views/note.crest":   noteCrest,
		"views/note_test.go": noteTest,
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

func TestDynamicEventAttrRejected(t *testing.T) {
	for _, src := range []string{`<img onerror={b.Name}>`, `<div onClick={b.Name}></div>`} {
		diags := compileOne(t, taskBoardGo, "task_board.crest", src)
		d := findDiag(diags, "W0313")
		if d == nil || !strings.Contains(d.Message, "inline event handlers run as script") {
			t.Fatalf("%s: diags = %+v", src, diags)
		}
	}
	if d := findDiag(compileOne(t, taskBoardGo, "task_board.crest", `<img onerror="x()">`), "W0313"); d != nil {
		t.Fatalf("static handler attribute flagged: %+v", d)
	}
}

func TestDynamicSrcdocRejected(t *testing.T) {
	for _, src := range []string{`<iframe srcdoc={b.Name}></iframe>`, `<iframe SrcDoc={b.Name}></iframe>`} {
		diags := compileOne(t, taskBoardGo, "task_board.crest", src)
		d := findDiag(diags, "W0313")
		if d == nil || !strings.Contains(d.Message, "srcdoc") {
			t.Fatalf("%s: diags = %+v", src, diags)
		}
	}
	if d := findDiag(compileOne(t, taskBoardGo, "task_board.crest", `<iframe srcdoc="<p>hi</p>"></iframe>`), "W0313"); d != nil {
		t.Fatalf("static srcdoc flagged: %+v", d)
	}
}
