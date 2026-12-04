package ast

import (
	"strings"
	"testing"
	"time"
)

const board = `<ul class="list">
  {for _, t := range b.Tasks key t.ID}
    <li class:done={t.Done} on:click={b.Toggle(ToggleTask{ID: t.ID})}>{t.Title}</li>
  {/for}
</ul>
{if b.Open}<p show={$open}>open</p>{else if b.Saving}<p>saving</p>{else}<p>closed</p>{/if}
<input type="checkbox" checked={b.Done} disabled>
`

func TestParseStructure(t *testing.T) {
	f := Parse("board.crest", []byte(board))
	if len(f.Errors) > 0 {
		t.Fatalf("errors: %v", f.Errors)
	}
	ul := f.Nodes[0].(*Element)
	if ul.Tag != "ul" || ul.StaticAttr("class") != "list" {
		t.Fatalf("ul = %+v", ul)
	}
	var loop *ForNode
	for _, n := range ul.Children {
		if fn, ok := n.(*ForNode); ok {
			loop = fn
		}
	}
	if loop == nil || loop.Clause != "_, t := range b.Tasks" || loop.Key != "t.ID" {
		t.Fatalf("for = %+v", loop)
	}
	if loop.KeyPos.Line != 2 || loop.KeyPos.Col != 34 {
		t.Fatalf("key pos = %v", loop.KeyPos)
	}
	var li *Element
	for _, n := range loop.Body {
		if e, ok := n.(*Element); ok {
			li = e
		}
	}
	if a := li.Attr("on:click"); a == nil || a.Kind != AttrExpr || a.Value != "b.Toggle(ToggleTask{ID: t.ID})" {
		t.Fatalf("on:click = %+v", a)
	}
	if a := li.Attr("class:done"); a.ValuePos.Line != 3 || a.ValuePos.Col != 21 {
		t.Fatalf("class:done value pos = %v", a.ValuePos)
	}
	if e := li.Children[0].(*ExprNode); e.Src != "t.Title" || e.Pos.Line != 3 {
		t.Fatalf("expr = %+v", e)
	}

	var ifn *IfNode
	var input *Element
	for _, n := range f.Nodes {
		switch x := n.(type) {
		case *IfNode:
			ifn = x
		case *Element:
			if x.Tag == "input" {
				input = x
			}
		}
	}
	if len(ifn.Branches) != 2 || !ifn.HasElse || ifn.Branches[1].Cond != "b.Saving" || len(ifn.Else) != 1 {
		t.Fatalf("if = %+v", ifn)
	}
	if input.Attr("disabled").Kind != AttrBare || input.StaticAttr("disabled") != "true" || len(input.Children) != 0 {
		t.Fatalf("input = %+v", input)
	}
}

func TestRawBodyVerbatim(t *testing.T) {
	src := "<div>\n<CodeShot lang=\"go\">\nfunc main() {\n\tfmt.Println(\"hello, {fletch}\") // <b>not a tag</b>\n}\n</CodeShot>\n<p>{x}</p></div>"
	f := Parse("doc.crest", []byte(src), WithRawTags(func(tag string) bool { return tag == "CodeShot" }))
	if len(f.Errors) > 0 {
		t.Fatalf("errors: %v", f.Errors)
	}
	div := f.Nodes[0].(*Element)
	var shot, p *Element
	for _, n := range div.Children {
		if e, ok := n.(*Element); ok {
			if e.Tag == "CodeShot" {
				shot = e
			} else {
				p = e
			}
		}
	}
	want := "\nfunc main() {\n\tfmt.Println(\"hello, {fletch}\") // <b>not a tag</b>\n}\n"
	if !shot.Raw || shot.RawBody != want || len(shot.Children) != 0 {
		t.Fatalf("raw body = %q", shot.RawBody)
	}
	if shot.RawPos.Line != 2 || shot.RawPos.Col != 21 {
		t.Fatalf("raw pos = %v", shot.RawPos)
	}
	if _, ok := p.Children[0].(*ExprNode); !ok {
		t.Fatalf("expression after raw body not parsed: %+v", p.Children)
	}
}

func TestScriptBodyIsText(t *testing.T) {
	f := Parse("s.crest", []byte(`<script>if (a) { b() }</script>`))
	if len(f.Errors) > 0 {
		t.Fatal(f.Errors)
	}
	el := f.Nodes[0].(*Element)
	if tx, ok := el.Children[0].(*TextNode); !ok || tx.Value != "if (a) { b() }" {
		t.Fatalf("script children = %+v", el.Children)
	}
}

func TestErrorTolerance(t *testing.T) {
	src := "<div>\n  <span>{a.B\n  <p>ok {c}</p>\n</div>\n{/if}\n<em>"
	f := Parse("bad.crest", []byte(src))
	msgs := []string{}
	for _, e := range f.Errors {
		msgs = append(msgs, e.Error())
	}
	joined := strings.Join(msgs, "\n")
	for _, want := range []string{
		"bad.crest:2:9: unterminated {",
		"bad.crest:2:3: unclosed <span>",
		"bad.crest:5:1: {/if} without a matching {if}",
		"bad.crest:6:1: unclosed <em>",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in\n%s", want, joined)
		}
	}
	div := f.Nodes[0].(*Element)
	span := div.Children[1].(*Element)
	var p *Element
	for _, n := range span.Children {
		if e, ok := n.(*Element); ok && e.Tag == "p" {
			p = e
		}
	}
	if p == nil {
		t.Fatalf("parser did not recover <p> after the broken expression: %#v", span.Children)
	}
	if e, ok := p.Children[1].(*ExprNode); !ok || e.Src != "c" || e.Pos.Line != 3 || e.Pos.Col != 10 {
		t.Fatalf("recovered expr = %#v", p.Children)
	}
}

func TestConstructors(t *testing.T) {
	el := Elem("img", ExprAttr("src", AssetCall("gen/a.1234.png")), Attr("alt", "x"), Text("t"))
	if len(el.Attrs) != 2 || len(el.Children) != 1 || el.Attrs[0].Value != `asset("gen/a.1234.png")` || el.StaticAttr("alt") != "x" {
		t.Fatalf("elem = %+v", el)
	}
}

func TestMalformedTagsTerminate(t *testing.T) {
	inputs := []string{
		"<x</div>",
		"<x/",
		"<x /",
		"<x / y>",
		"<x a=1 /b>",
		"<x a /c d>",
		"<div</div><p>ok</p>",
		"<x</",
		"<a b=\"c\"/d/e>",
	}
	raw := func(string) bool { return true }
	for _, src := range inputs {
		done := make(chan *File, 2)
		go func() {
			done <- Parse("m.crest", []byte(src))
			done <- Parse("m.crest", []byte(src), WithRawTags(raw))
		}()
		for range 2 {
			select {
			case f := <-done:
				if len(f.Errors) == 0 {
					t.Errorf("%q: no errors reported", src)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("Parse(%q) did not terminate", src)
			}
		}
	}
}

func TestParseOptionalAndSpreadAttrs(t *testing.T) {
	f := Parse("c.crest", []byte(`<a aria-current?={p.Current} alt={""}></a><Card {...p.Card} title="x" />`))
	if len(f.Errors) > 0 {
		t.Fatalf("errors: %v", f.Errors)
	}
	a := f.Nodes[0].(*Element)
	if o := a.Attr("aria-current"); o == nil || !o.Optional || o.Kind != AttrExpr || o.Value != "p.Current" {
		t.Fatalf("aria-current = %+v", o)
	}
	if alt := a.Attr("alt"); alt == nil || alt.Optional {
		t.Fatalf("alt = %+v", alt)
	}
	card := f.Nodes[1].(*Element)
	s := card.Attrs[0]
	if !s.Spread || s.Name != "..." || s.Value != "p.Card" || s.Pos.Col != 49 || s.ValuePos.Col != 53 {
		t.Fatalf("spread = %+v", s)
	}
	if card.StaticAttr("title") != "x" {
		t.Fatalf("title = %+v", card.Attrs[1])
	}

	for _, src := range []string{`<a x?="y"></a>`, `<a x?></a>`} {
		if f := Parse("e.crest", []byte(src)); len(f.Errors) == 0 || !strings.Contains(f.Errors[0].Msg, "x? needs a {expression}") {
			t.Errorf("%s: errors = %v", src, f.Errors)
		}
	}
}

// Alpine.js directives parse as plain attributes: quoted values, braces
// included, are static text and never Crest expressions.
func TestParseAlpineAttributes(t *testing.T) {
	src := `<div x-data="{ open: false, n: {a: 1} }" x-on:click.prevent="open = !open" @click.outside="open = false" :class="{ 'on': open }" x-transition:enter="ease-out" x-data2='{ "k": "}" }' x-cloak class:on={d.On}></div>`
	f := Parse("a.crest", []byte(src))
	if len(f.Errors) > 0 {
		t.Fatalf("errors: %v", f.Errors)
	}
	el := f.Nodes[0].(*Element)
	for name, want := range map[string]string{
		"x-data":             "{ open: false, n: {a: 1} }",
		"x-on:click.prevent": "open = !open",
		"@click.outside":     "open = false",
		":class":             "{ 'on': open }",
		"x-transition:enter": "ease-out",
		"x-data2":            `{ "k": "}" }`,
	} {
		a := el.Attr(name)
		if a == nil || a.Kind != AttrStatic || a.Value != want {
			t.Errorf("%s = %+v, want static %q", name, a, want)
		}
	}
	if a := el.Attr("x-cloak"); a == nil || a.Kind != AttrBare {
		t.Errorf("x-cloak = %+v", a)
	}
	if a := el.Attr("class:on"); a == nil || a.Kind != AttrExpr || a.Value != "d.On" {
		t.Errorf("class:on = %+v", a)
	}
	if len(el.Attrs) != 8 {
		t.Errorf("attrs = %d", len(el.Attrs))
	}
}
