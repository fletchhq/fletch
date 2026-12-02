package slot

import (
	"bytes"
	"context"
	"testing"
)

func TestWriteHTMLAnchorsAndEscaping(t *testing.T) {
	row := Template{Statics: []string{"<li", ">", "</li>"}, Kinds: []SlotKind{Attr, Text}, Names: []string{"class", ""}}
	r := &Rendered{
		Template: Template{
			Statics: []string{"<p>" + OpenAnchor(0), CloseAnchor(0) + "</p><input", "><ul>" + OpenAnchor(2), CloseAnchor(2) + "</ul>" + OpenAnchor(3), CloseAnchor(3)},
			Kinds:   []SlotKind{Text, Attr, List, Block},
			Names:   []string{"", "checked", "", ""},
		},
		Dynamic: map[int]any{
			0: "<b>&",
			1: true,
			2: &Keyed{Template: row, Items: []Item{
				{Key: "1", Dynamic: map[int]any{0: `a"b`, 1: "one"}},
				{Key: "2", Dynamic: map[int]any{0: false, 1: "two"}},
			}},
			3: (*Rendered)(nil),
		},
	}
	var b bytes.Buffer
	if err := WriteHTML(&b, r); err != nil {
		t.Fatal(err)
	}
	want := `<p><!--f0-->&lt;b&gt;&amp;<!--/f0--></p><input checked><ul><!--f2-->` +
		`<!--fr--><li class="a&#34;b">one</li><!--/fr--><!--fr--><li>two</li><!--/fr-->` +
		`<!--/f2--></ul><!--f3--><!--/f3-->`
	if b.String() != want {
		t.Fatalf("got\n%s\nwant\n%s", b.String(), want)
	}
}

func TestTrack(t *testing.T) {
	var nilTrack *Track
	if !nilTrack.Dirty("X") || nilTrack.Context() == nil {
		t.Fatal("nil track must be all-dirty with a background context")
	}
	tr := NewTrack(context.Background())
	if tr.Dirty("Count") || tr.Marked() {
		t.Fatal("fresh track is clean")
	}
	tr.Mark("Count")
	if !tr.Dirty("Items", "Count") || tr.Dirty("Items") {
		t.Fatal("Mark")
	}
	tr.MarkAll()
	if !tr.Dirty("Items") {
		t.Fatal("MarkAll")
	}
}

func TestIsShared(t *testing.T) {
	var (
		s Shared[bool]
		l Local[bool]
	)
	if !IsShared(&s) || IsShared(&l) || IsShared(s) || IsShared(nil) {
		t.Fatal("IsShared must hold for a *Shared only")
	}
}
