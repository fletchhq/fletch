package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/fletchhq/fletch/assets/pipeline"
)

func genFile(fp string, statics ...string) []byte {
	var b strings.Builder
	b.WriteString("package views\n\nvar crestTplPage0 = slot.Template{\nFingerprint: " + strconv.Quote(fp) + ",\nStatics: []string{\n")
	for _, s := range statics {
		b.WriteString(strconv.Quote(s) + ",\n")
	}
	b.WriteString("},\nKinds: []slot.SlotKind{slot.Text},\nNames: []string{\"\"},\n}\n\nfunc (p *Page) Render() { crestCW.Raw(" + strconv.Quote(statics[0]) + ") }\n")
	return []byte(b.String())
}

func TestStaticTextChanges(t *testing.T) {
	old := genFile("aaaa", "<main>\n  <p>Original</p>\n  <h1><!--f0-->", "<!--/f0--></h1></main>")
	cases := []struct {
		name string
		cur  []byte
		ok   bool
		want textPatch
	}{
		{"text", genFile("bbbb", "<main>\n  <p>Updated text</p>\n  <h1><!--f0-->", "<!--/f0--></h1></main>"), true, textPatch{From: "Original", To: "Updated text", Whole: true}},
		{"entity", genFile("bbbb", "<main>\n  <p>Tom &amp; Jerry</p>\n  <h1><!--f0-->", "<!--/f0--></h1></main>"), true, textPatch{From: "Original", To: "Tom & Jerry", Whole: true}},
		{"tag", genFile("bbbb", "<main>\n  <b>Original</b>\n  <h1><!--f0-->", "<!--/f0--></h1></main>"), false, textPatch{}},
		{"attribute", genFile("bbbb", "<main>\n  <p class=\"x\">Original</p>\n  <h1><!--f0-->", "<!--/f0--></h1></main>"), false, textPatch{}},
		{"slot shape", genFile("bbbb", "<main>\n  <p>Original</p>\n  <h1><!--f0-->", "<!--/f0--></h1>", "</main>"), false, textPatch{}},
		{"two runs", genFile("bbbb", "<main>\n  <p>Updated</p>\n  <h1>X<!--f0-->", "<!--/f0--></h1></main>"), false, textPatch{}},
	}
	for _, c := range cases {
		text, rewrites, ok := staticTextChanges(old, c.cur)
		if ok != c.ok {
			t.Errorf("%s: ok = %v, want %v", c.name, ok, c.ok)
			continue
		}
		if !ok {
			continue
		}
		if len(text) != 2 || text[0] != c.want || text[1] != c.want {
			t.Errorf("%s: patches %+v", c.name, text)
		}
		if got := string(applyHTMLPatches([]byte("<p>Original</p><p>Original text</p>"), rewrites[:1])); !strings.HasPrefix(got, "<p>"+strings.ReplaceAll(c.want.To, "&", "&amp;")+"</p><p>Original text</p>") {
			t.Errorf("%s: rewritten HTML %q", c.name, got)
		}
	}
	if _, _, ok := staticTextChanges(old, []byte(strings.Replace(string(old), "func (p *Page)", "func (q *Page)", 1))); ok {
		t.Error("a code change was taken for a text change")
	}
	if _, _, ok := textRun("<script>var a = 1", "<script>var a = 2"); ok {
		t.Error("a script change was taken for a text change")
	}
	if _, _, ok := textRun("abc", "abd"); ok {
		t.Error("a string with no tag was taken for text")
	}
}

// TestDevTextOnlyTemplateChangeKeepsTheApp: when the templates' static text
// is all that changed, the upstream process and port stay and browsers get
// a statics event, not a reload.
func TestDevTextOnlyTemplateChangeKeepsTheApp(t *testing.T) {
	fb := &fakeBuild{}
	s, ts := newTestDev(t, fb, &fakeAssets{})
	swapOK := true
	s.textSwap = func(_ context.Context, paths []string) ([]textPatch, []htmlPatch, bool) {
		return []textPatch{{From: "v=1", To: "Updated", Whole: true}}, []htmlPatch{{from: []byte(">v=1<"), to: []byte(">Updated<")}}, swapOK
	}
	events := sse(t, ts.URL)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	running := current(s)

	s.changed(t.Context(), []string{"views/page.crest"})
	e := expectEvent(t, events, "statics")
	if len(e.Patches) != 1 || e.Patches[0].To != "Updated" || len(e.Paths) != 1 {
		t.Fatalf("statics event %+v", e)
	}
	if cur := current(s); cur != running || cur.addr != running.addr || fb.n != 1 {
		t.Fatal("a text-only template change restarted the app")
	}
	if _, body := get(t, ts.URL+"/", "text/html"); !strings.Contains(body, "<p>Updated</p>") {
		t.Fatalf("page after the text change: %q", body)
	}

	s.changed(t.Context(), []string{"views/page.crest", "views/page.go"})
	expectEvent(t, events, "reload")
	if fb.n != 2 {
		t.Fatal("a Go change with the template did not rebuild")
	}
	swapOK = false
	s.changed(t.Context(), []string{"views/page.crest"})
	expectEvent(t, events, "reload")
	if _, body := get(t, ts.URL+"/", "text/html"); !strings.Contains(body, "v=3") {
		t.Fatalf("a structural template change did not rebuild: %q", body)
	}
}

// TestDevTextOnlyTemplateChangeNeverReloads: the asset pipeline asks for a
// reload when a .crest file changes, but a text swap must send only statics
// (and CSS swaps), or the browser reloads and drops its live connection.
func TestDevTextOnlyTemplateChangeNeverReloads(t *testing.T) {
	fa := &fakeAssets{}
	s, ts := newTestDev(t, &fakeBuild{}, fa)
	s.textSwap = func(_ context.Context, paths []string) ([]textPatch, []htmlPatch, bool) {
		return []textPatch{{From: "v=1", To: "Updated", Whole: true}}, nil, true
	}
	events := sse(t, ts.URL)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	fa.mu.Lock()
	fa.events = []pipeline.DevEvent{
		{Kind: pipeline.DevCSS, Paths: []string{"app.css"}},
		{Kind: pipeline.DevReload, Paths: []string{"views/page.crest"}},
	}
	fa.mu.Unlock()

	s.changed(t.Context(), []string{"views/page.crest"})
	var got []string
	timeout := time.After(5 * time.Second)
	settle := (<-chan time.Time)(nil)
	for done := false; !done; {
		select {
		case e := <-events:
			got = append(got, e.Type)
			if e.Type == "statics" {
				settle = time.After(300 * time.Millisecond)
			}
		case <-settle:
			done = true
		case <-timeout:
			t.Fatalf("no statics event; got %v", got)
		}
	}
	if !slices.Contains(got, "statics") || slices.Contains(got, "reload") || slices.Contains(got, "error") {
		t.Fatalf("events after a text-only edit: %v, want statics and css only", got)
	}
	if len(fa.changed) == 0 || !slices.Contains(got, "css") {
		t.Fatalf("the CSS swap was dropped: %v", got)
	}
}

// TestDevBuilderSwapsTemplateText edits a real template's text and markup.
func TestDevBuilderSwapsTemplateText(t *testing.T) {
	pageMain := strings.Replace(appMain, `"github.com/fletchhq/fletch/router"`, "\"github.com/fletchhq/fletch/router\"\n\n\t\"example.com/app/views\"", 1)
	pageMain = strings.Replace(pageMain, `r.Handle(http.MethodGet, "/hello"`, `r.Handle(http.MethodGet, "/page", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			(&views.Page{Title: "T"}).Render(r.Context(), w)
		}))
		r.Handle(http.MethodGet, "/hello"`, 1)
	dir := fletchApp(t, map[string]string{
		"main.go":          pageMain,
		"views/page.go":    "package views\n\ntype Page struct{ Title string }\n",
		"views/page.crest": "<main>\n  <h1>{p.Title}</h1>\n  <p>Original</p>\n</main>\n",
	})
	b := newDevBuilder(testLog{t})
	s, ts := newTestDev(t, &fakeBuild{}, &fakeAssets{})
	s.build, s.textSwap = b.build, b.swapText
	events := sse(t, ts.URL)
	s.rebuild(t.Context())
	expectEvent(t, events, "reload")
	running := current(s)
	if _, body := get(t, ts.URL+"/page", "text/html"); !strings.Contains(body, "<p>Original</p>") {
		t.Fatalf("first page: %q", body)
	}

	page := filepath.Join(dir, "views", "page.crest")
	if err := os.WriteFile(page, []byte("<main>\n  <h1>{p.Title}</h1>\n  <p>Updated</p>\n</main>\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	s.changed(t.Context(), []string{"views/page.crest"})
	e := expectEvent(t, events, "statics")
	if len(e.Patches) != 1 || e.Patches[0] != (textPatch{From: "Original", To: "Updated", Whole: true}) {
		t.Fatalf("statics event %+v", e)
	}
	if cur := current(s); cur != running || cur.addr != running.addr {
		t.Fatal("the upstream changed on a text-only edit")
	}
	if _, body := get(t, ts.URL+"/page", "text/html"); !strings.Contains(body, "<p>Updated</p>") {
		t.Fatalf("page after the text edit: %q", body)
	}

	if err := os.WriteFile(page, []byte("<main>\n  <h1>{p.Title}</h1>\n  <p class=\"x\">Updated</p>\n</main>\n"), 0o644); err != nil {
		t.Fatalf("os.WriteFile: %v", err)
	}
	s.changed(t.Context(), []string{"views/page.crest"})
	expectEvent(t, events, "reload")
	if cur := current(s); cur == running {
		t.Fatal("a markup edit did not restart the app")
	}
	if _, body := get(t, ts.URL+"/page", "text/html"); !strings.Contains(body, `<p class="x">Updated</p>`) {
		t.Fatalf("page after the markup edit: %q", body)
	}
}
