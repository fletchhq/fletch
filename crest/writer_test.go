package crest

import (
	"bytes"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
)

func TestWriterAttrNeutralizesUnsafeValues(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b)
	w.Raw("<a")
	w.Attr("href", "  javascript:alert(1)")
	w.Attr("onmouseover", "alert(1)")
	w.Attr("src", "/a.png")
	w.Raw(">")
	if got, want := b.String(), `<a href="`+slot.UnsafeURL+`" src="/a.png">`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}
