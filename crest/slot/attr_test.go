package slot

import (
	"bytes"
	"strings"
	"testing"
)

func TestSafeAttr(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   any
		want any
	}{
		{"onclick", "alert(1)", false},
		{"ONERROR", "x", false},
		{"onload", true, false},
		{"href", "javascript:alert(1)", UnsafeURL},
		{"href", " \x01\tJaVa\nScRiPt:alert(1)", UnsafeURL},
		{"src", "vbscript:msgbox", UnsafeURL},
		{"action", "data:text/html,<script>alert(1)</script>", UnsafeURL},
		{"formaction", "javascript:x", UnsafeURL},
		{"xlink:href", "javascript:x", UnsafeURL},
		{"poster", "data:image/svg+xml,<svg onload=alert(1)>", UnsafeURL},
		{"cite", "javascript:x", UnsafeURL},
		{"data", "javascript:x", UnsafeURL},
		{"src", "data:image/png;base64,AAAA", "data:image/png;base64,AAAA"},
		{"href", "/boards/1?x=javascript:y", "/boards/1?x=javascript:y"},
		{"href", "https://example.com/", "https://example.com/"},
		{"href", "mailto:a@b.c", "mailto:a@b.c"},
		{"title", "javascript:x", "javascript:x"},
		{"one", "x", false},
		{"on", "x", "x"},
	} {
		if got := SafeAttr(tc.name, tc.in); got != tc.want {
			t.Errorf("SafeAttr(%q, %q) = %v, want %v", tc.name, tc.in, got, tc.want)
		}
	}
}

func TestWriteHTMLNeutralizesUnsafeAttrs(t *testing.T) {
	r := &Rendered{
		Template: Template{
			Statics: []string{"<a", "", ">x</a>"},
			Kinds:   []SlotKind{Attr, Attr},
			Names:   []string{"href", "onclick"},
		},
		Dynamic: map[int]any{0: "javascript:alert(1)", 1: "alert(1)"},
	}
	var b bytes.Buffer
	_ = WriteHTML(&b, r)
	if got, want := b.String(), `<a href="`+UnsafeURL+`">x</a>`; got != want {
		t.Fatalf("got %s, want %s", got, want)
	}
	if strings.Contains(b.String(), "alert") {
		t.Fatal("unsafe value leaked")
	}
}

func TestSafeAttrDropsSrcdoc(t *testing.T) {
	for _, name := range []string{"srcdoc", "SrcDoc", "SRCDOC"} {
		if got := SafeAttr(name, `<script>alert(1)</script>`); got != false {
			t.Errorf("SafeAttr(%q) = %v, want false", name, got)
		}
	}
}
