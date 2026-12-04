package ui_test

import (
	"context"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/admin/ui"
	"github.com/fletchhq/fletch/crest"
)

func render(t *testing.T, c crest.Component) string {
	t.Helper()
	var b strings.Builder
	if err := c.Render(context.Background(), &b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestComponentsRender(t *testing.T) {
	for _, c := range []struct {
		name string
		c    crest.Component
		want []string
		not  []string
	}{
		{"card", ui.Card{Title: "Revenue", Children: crest.RawString(`<p>x</p>`)},
			[]string{`<section class="card">`, `<h2 class="card-title">Revenue</h2>`, `<p>x</p>`}, nil},
		{"untitled card", ui.Card{Children: crest.RawString(`<p>x</p>`)}, []string{`<p>x</p>`}, []string{"card-head"}},
		{"table", ui.Table{Columns: []ui.Column{{Label: "Name"}, {Label: "Total", Numeric: true}}, Empty: "No orders"},
			[]string{`>Name</th>`, `class="num"`, "No orders", `href="#i-inbox"`}, nil},
		{"primary link", ui.Button{Label: "New", Href: "/admin/x/new", Variant: "primary", Icon: "plus"},
			[]string{`<a class="btn btn-primary" href="/admin/x/new">`, `href="#i-plus"`}, []string{"<button"}},
		{"submit", ui.Button{Label: "Save", Type: "submit", Small: true, Disabled: true},
			[]string{`type="submit"`, `class="btn btn-sm"`, "disabled"}, nil},
		{"unknown variant", ui.Button{Label: "X", Variant: `"><script>`}, []string{`class="btn"`}, []string{"<script>"}},
		{"field", ui.Field{Label: "Email", For: "email", Required: true, Error: "Required", Children: crest.RawString(`<input id="email">`)},
			[]string{`for="email"`, `class="req"`, `<input id="email">`, `role="alert"`, "has-error"}, nil},
		{"badge", ui.Badge{Text: "Paid", Tone: "success"}, []string{`class="badge tone-success"`, "Paid"}, nil},
		{"badge unknown tone", ui.Badge{Text: "?", Tone: "evil"}, []string{"tone-neutral"}, []string{"evil"}},
		{"dialog", ui.Dialog{Title: "Refund", Trigger: "Refund…", Children: crest.RawString("<p>Sure?</p>")},
			[]string{`x-data="adminDialog"`, `role="dialog"`, "x-cloak", "Refund…", "<p>Sure?</p>"}, []string{"dialog-foot"}},
		{"toast", ui.Toast{Text: "Saved", Tone: "success"}, []string{`role="status"`, "tone-success", "Saved"}, nil},
		{"pagination", ui.Pagination{Page: 2, Pages: 5, PrevHref: "?page=1"},
			[]string{`href="?page=1"`, "2 / 5", `aria-disabled="true"`}, nil},
		{"empty", ui.EmptyState{Text: "Nothing yet"}, []string{`href="#i-inbox"`, "Nothing yet"}, nil},
		{"stat", ui.Stat{Label: "Orders", Value: "1,204", Delta: "+4.2%", Tone: "success"},
			[]string{"stat-value mono", "1,204", "stat-delta mono tone-success"}, nil},
		{"escaped", ui.Badge{Text: `<img src=x onerror=alert(1)>`}, []string{"&lt;img"}, []string{"<img"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := render(t, c.c)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in\n%s", w, got)
				}
			}
			for _, n := range c.not {
				if strings.Contains(got, n) {
					t.Errorf("unexpected %q in\n%s", n, got)
				}
			}
			if strings.Contains(got, "style=") {
				t.Errorf("inline style in\n%s", got)
			}
		})
	}
}
