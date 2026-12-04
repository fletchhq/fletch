package live

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
)

type namedView struct {
	Open  Local[bool]
	Draft Shared[string]
}

func (v *namedView) Mount(*Ctx) error { return nil }

func (v *namedView) RenderSlots(*slot.Track) slot.Rendered {
	return slot.Rendered{Template: slot.Template{Fingerprint: "n", Statics: []string{"<p></p>"}}, Signals: map[int]any{0: v.Open.Get(), 1: v.Draft.Get()}}
}

func (v *namedView) CrestSignalNames() []string { return []string{"Open", "Draft"} }

func deadRender(t *testing.T, h *Handler, header string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Names", header)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Body.String()
}

func TestSignalNamesOnTheRoot(t *testing.T) {
	on := func(r *http.Request) bool { return r.Header.Get("X-Names") == "1" }
	h := New(func() Component { return &namedView{} }, WithSignalNames(on))
	if body := deadRender(t, h, "1"); !strings.Contains(body, ` data-f-signals="{&#34;Draft&#34;:1,&#34;Open&#34;:0}"`) {
		t.Fatalf("signal names missing:\n%s", body)
	}
	if body := deadRender(t, h, ""); strings.Contains(body, "data-f-signals") {
		t.Fatalf("names written when the predicate is false:\n%s", body)
	}
	if body := deadRender(t, New(func() Component { return &namedView{} }), "1"); strings.Contains(body, "data-f-signals") {
		t.Fatalf("names written without WithSignalNames:\n%s", body)
	}
}
