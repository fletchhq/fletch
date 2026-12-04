package crest

import (
	"bytes"
	"context"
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

func TestWriterAttrARIABools(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b)
	w.Raw("<button")
	w.Attr("aria-pressed", true)
	w.Attr("ARIA-Invalid", false)
	w.Attr("disabled", true)
	w.Attr("hidden", false)
	w.Raw(">")
	if got, want := b.String(), `<button aria-pressed="true" ARIA-Invalid="false" disabled>`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
}

func TestWriterOptionalAttr(t *testing.T) {
	var b bytes.Buffer
	w := NewWriter(&b)
	w.Raw("<a")
	w.OptionalAttr("aria-current", "")
	w.OptionalAttr("data-tone", "ok")
	w.OptionalAttr("aria-busy", false)
	w.OptionalAttr("aria-live", true)
	w.OptionalAttr("hidden", true)
	w.OptionalAttr("title", nil)
	w.OptionalAttr("href", "javascript:x")
	w.Raw(">")
	if got, want := b.String(), `<a data-tone="ok" aria-live="true" hidden href="`+slot.UnsafeURL+`">`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if v := OptionalAttrValue("aria-x", false); v != false {
		t.Fatalf("OptionalAttrValue(false) = %v", v)
	}
	if v := NamedAttrValue("aria-x", false); v != "false" {
		t.Fatalf("NamedAttrValue(aria false) = %v", v)
	}
}

func TestRaw(t *testing.T) {
	for _, c := range []Component{Raw([]byte("<main>&</main>")), RawString("<main>&</main>")} {
		var b bytes.Buffer
		if err := c.Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		if b.String() != "<main>&</main>" {
			t.Fatalf("got %s", b.String())
		}
	}
}

type countingStringer struct {
	calls  int
	values []string
}

func (s *countingStringer) String() string {
	v := s.values[min(s.calls, len(s.values)-1)]
	s.calls++
	return v
}

// The plain writer and a Live slot each evaluate an optional value once and
// agree on it, even for a Stringer that answers differently each call.
func TestOptionalAttrStringsOnce(t *testing.T) {
	for _, values := range [][]string{{"first", "second", "third"}, {"", "late", "later"}} {
		plain := &countingStringer{values: values}
		var b bytes.Buffer
		w := NewWriter(&b)
		w.OptionalAttr("title", plain)

		live := &countingStringer{values: values}
		v := OptionalAttrValue("title", live)
		var lb bytes.Buffer
		lw := NewWriter(&lb)
		lw.Attr("title", v)

		if plain.calls != 1 || live.calls != 1 {
			t.Errorf("%v: String called %d times plain, %d times Live; want 1", values, plain.calls, live.calls)
		}
		if b.String() != lb.String() {
			t.Errorf("%v: plain %q, Live %q", values, b.String(), lb.String())
		}
	}
}

func TestWriterTextMatchesEscapeHTML(t *testing.T) {
	cases := []any{"", "plain", `<script>alert("x");</script>`, "a & b's", "&", "trailing<", "フレームワーク — ok", 0, 7, int32(-42), int64(1) << 40, 3.5, true, nil}
	for _, v := range cases {
		var b bytes.Buffer
		w := NewWriter(&b)
		w.Text(v)
		if got, want := b.String(), EscapeHTML(Stringify(v)); got != want {
			t.Errorf("Text(%#v) = %q, want %q", v, got, want)
		}
	}
}

func TestWriterTextStringAllocs(t *testing.T) {
	var b bytes.Buffer
	b.Grow(1 << 10)
	w := NewWriter(&b)
	allocs := testing.AllocsPerRun(100, func() {
		b.Reset()
		w.TextString("A computer scientist is someone who fixes things that aren't broken.")
		w.TextInt(12345)
	})
	if allocs != 0 {
		t.Fatalf("allocated %v times", allocs)
	}
}
