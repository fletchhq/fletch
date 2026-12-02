package lsp

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
)

const viewGo = "package views\n\ntype View struct {\n\tTitle string\n\tName  string\n\tItems []string\n}\n"

func viewDir(t *testing.T) (dir, uri string) {
	t.Helper()
	dir = t.TempDir()
	writeFiles(t, dir, map[string]string{"views/view.go": viewGo})
	return dir, pathToURI(filepath.Join(dir, "views", "view.crest"))
}

type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

type hoverResult struct {
	Contents markupContent `json:"contents"`
	Range    *Range        `json:"range"`
}

func TestProxyTranslatesPositions(t *testing.T) {
	dir, uri := viewDir(t)
	realGo := pathToURI(filepath.Join(dir, "views", "view.go"))
	fake, opt := withFakeGopls(t, realGo)
	c := startServer(t, opt)
	init := c.initialize(dir)

	caps := init["capabilities"].(map[string]any)
	for _, k := range []string{"semanticTokensProvider", "executeCommandProvider", "codeLensProvider"} {
		if _, ok := caps[k]; ok {
			t.Errorf("capability %s was not stripped", k)
		}
	}
	var triggers []string
	for _, x := range caps["completionProvider"].(map[string]any)["triggerCharacters"].([]any) {
		triggers = append(triggers, x.(string))
	}
	for _, want := range []string{".", "{", "<", "$", ":", " "} {
		if !slices.Contains(triggers, want) {
			t.Errorf("trigger %q missing from %q", want, triggers)
		}
	}
	if td, _ := fake.initCaps["textDocument"].(map[string]any); td["semanticTokens"] != nil {
		t.Error("client semantic token capability reached gopls")
	}

	text := "<p>{v.Name}</p>\n<i>{  v.Nmae }</i>\n"
	c.open(uri, text)
	diags := c.diagnostics(uri, func(d []Diagnostic) bool { return len(d) > 0 })
	if len(diags) != 1 || diags[0].Range != rangeOf(t, text, "Nmae") || diags[0].Message != "s.Nmae undefined" {
		t.Fatalf("diagnostics = %+v, want only the Nmae error at %+v", diags, rangeOf(t, text, "Nmae"))
	}
	goURI := goURIFor(uri)
	goText := fake.text(goURI)
	if goText == "" || strings.Contains(goText, "Code generated") || strings.Contains(goText, "DO NOT EDIT") {
		t.Fatalf("gopls got:\n%.200s", goText)
	}

	var h hoverResult
	c.request("textDocument/hover", at(uri, posOf(t, text, "Name}", 2)), &h)
	if h.Contents.Value != "go:Name" || h.Range == nil || *h.Range != rangeOf(t, text, "Name}<").withLen(4) {
		t.Fatalf("hover = %+v", h)
	}

	var list struct {
		Items []map[string]any `json:"items"`
	}
	c.request("textDocument/completion", at(uri, posOf(t, text, "Name}", 2)), &list)
	if len(list.Items) != 1 {
		t.Fatalf("completion = %+v", list)
	}
	item := list.Items[0]
	if _, ok := item["command"]; ok {
		t.Error("completion command not stripped")
	}
	if _, ok := item["additionalTextEdits"]; ok {
		t.Error("import edit outside the template was kept")
	}
	te := item["textEdit"].(map[string]any)["range"].(map[string]any)
	start := te["start"].(map[string]any)
	end := te["end"].(map[string]any)
	if want := posOf(t, text, "Name}", 0); int(start["line"].(float64)) != want.Line || int(start["character"].(float64)) != want.Character {
		t.Fatalf("completion edit starts at %v, want %v", start, want)
	}
	if want := posOf(t, text, "Name}", 2); int(end["character"].(float64)) != want.Character {
		t.Fatalf("completion edit ends at %v, want %v", end, want)
	}

	var locs []Location
	c.request("textDocument/definition", at(uri, posOf(t, text, "Nmae", 1)), &locs)
	if len(locs) != 2 || locs[0].URI != realGo || locs[1].URI != uri || locs[1].Range != rangeOf(t, text, "Nmae") {
		t.Fatalf("definition = %+v", locs)
	}

	var none any
	c.request("textDocument/hover", at(uri, posOf(t, text, "<i>", 1)), &none)
	if none != nil {
		t.Fatalf("hover on markup = %v", none)
	}
	c.shutdown()
}

func (r Range) withLen(n int) Range {
	r.End = Position{Line: r.Start.Line, Character: r.Start.Character + n}
	return r
}

// TestLastGoodMapAfterSyntaxError: a template that stops parsing keeps the
// last good Go in gopls, and positions after the broken region still map.
func TestLastGoodMapAfterSyntaxError(t *testing.T) {
	dir, uri := viewDir(t)
	fake, opt := withFakeGopls(t, "")
	c := startServer(t, opt)
	c.initialize(dir)
	good := "<p>{v.Name}</p>\n<i>{v.Nmae}</i>\n"
	c.open(uri, good)
	c.diagnostics(uri, func(d []Diagnostic) bool { return len(d) == 1 })
	goURI := goURIFor(uri)
	goodGo := fake.text(goURI)

	broken := "<h1>{v.Title</h1>\n<p>{v.Name}</p>\n<i>{v.Nmae}</i>\n"
	c.change(uri, 2, broken)
	diags := c.diagnostics(uri, func(d []Diagnostic) bool {
		return slices.ContainsFunc(d, func(x Diagnostic) bool { return x.Source == "crest" })
	})
	var crest, goDiag []Diagnostic
	for _, d := range diags {
		if d.Source == "crest" {
			crest = append(crest, d)
		} else {
			goDiag = append(goDiag, d)
		}
	}
	if len(crest) == 0 || crest[0].Code != "W0300" || crest[0].Range.Start != posOf(t, broken, "{v.Title", 0) {
		t.Fatalf("crest diagnostics = %+v", crest)
	}
	if len(goDiag) != 1 || goDiag[0].Range != rangeOf(t, broken, "Nmae") {
		t.Fatalf("gopls diagnostic not moved with the text: %+v, want %+v", goDiag, rangeOf(t, broken, "Nmae"))
	}
	if fake.text(goURI) != goodGo {
		t.Fatal("gopls got Go from a template that does not compile")
	}

	var h hoverResult
	c.request("textDocument/hover", at(uri, posOf(t, broken, "Name}", 1)), &h)
	if h.Contents.Value != "go:Name" || *h.Range != rangeOf(t, broken, "Name}").withLen(4) {
		t.Fatalf("hover after the error = %+v", h)
	}

	fixed := "<h1>{v.Title}</h1>\n<p>{v.Name}</p>\n<i>{v.Nmae}</i>\n"
	c.change(uri, 3, fixed)
	c.diagnostics(uri, func(d []Diagnostic) bool { return len(d) == 1 && d[0].Range == rangeOf(t, fixed, "Nmae") })
	if !strings.Contains(fake.text(goURI), "v.Title") {
		t.Fatal("gopls did not get the recompiled Go")
	}
	c.shutdown()
}

// TestSpliceWhileTyping: an edit inside one expression that breaks it is
// copied into gopls's Go text, so completion sees what was typed.
func TestSpliceWhileTyping(t *testing.T) {
	dir, uri := viewDir(t)
	fake, opt := withFakeGopls(t, "")
	c := startServer(t, opt)
	c.initialize(dir)
	c.open(uri, "<p>{v.Name}</p>\n<b>{v.Title}</b>\n")
	c.diagnostics(uri, func(d []Diagnostic) bool { return len(d) == 0 })

	typing := "<p>{v.}</p>\n<b>{v.Title}</b>\n"
	c.change(uri, 2, typing)
	c.diagnostics(uri, func(d []Diagnostic) bool { return len(d) > 0 })
	goText := fake.text(goURIFor(uri))
	if !strings.Contains(goText, "(v.)") || !strings.Contains(goText, "v.Title") {
		t.Fatalf("gopls Go text was not spliced:\n%s", goText)
	}
	var list struct {
		Items []struct {
			TextEdit struct {
				Range Range `json:"range"`
			} `json:"textEdit"`
		} `json:"items"`
	}
	pos := posOf(t, typing, "v.}", 2)
	c.request("textDocument/completion", at(uri, pos), &list)
	if len(list.Items) != 1 || list.Items[0].TextEdit.Range != (Range{Start: pos, End: pos}) {
		t.Fatalf("completion in spliced text = %+v, want an edit at %+v", list, pos)
	}
	var h hoverResult
	c.request("textDocument/hover", at(uri, posOf(t, typing, "Title", 1)), &h)
	if h.Contents.Value != "go:Title" || *h.Range != rangeOf(t, typing, "Title") {
		t.Fatalf("hover after the splice = %+v", h)
	}
	c.shutdown()
}

const pluginPage = "<f:icon name=\"lucide:check\" size=\"big\" nme=\"x\" />\n<CodeShot theme=\"dracula\">\nfmt.Println(\"{not crest\")\n</CodeShot>\n<p>{v.Name}</p>\n"

var iconSpec = plugin.ElementSpec{
	Tag: "f:icon", Description: "Inlines an SVG icon at build time.", Mode: plugin.StaticOnly, Version: "1",
	Attrs: []plugin.AttrSpec{
		{Name: "name", Type: plugin.String, Required: true},
		{Name: "class", Type: plugin.String},
		{Name: "size", Type: plugin.Int, Default: "20", Doc: "width and height in pixels"},
	},
}

// TestPluginElements covers completion, hover, and diagnostics for an
// in-process element and a third-party one read from describe --json,
// without gopls.
func TestPluginElements(t *testing.T) {
	dir, uri := viewDir(t)
	c := startServer(t, WithoutGopls(), WithElements(iconSpec), WithCompilerBinary(fakeCompiler(t)))
	init := c.initialize(dir)
	if _, ok := init["capabilities"].(map[string]any)["completionProvider"]; !ok {
		t.Fatal("no completion without gopls")
	}

	c.open(uri, pluginPage)
	diags := c.diagnostics(uri, func(d []Diagnostic) bool { return len(d) >= 3 })
	want := map[string]Range{
		`unknown attribute "nme" on <f:icon>`:             rangeOf(t, pluginPage, "nme"),
		`attribute size of <f:icon> must be an integer`:   rangeOf(t, pluginPage, "big"),
		`<CodeShot> is missing required attribute "lang"`: rangeOf(t, pluginPage, "<CodeShot"),
	}
	for _, d := range diags {
		if d.Source != "crest" {
			t.Errorf("diagnostic source %q", d.Source)
		}
		for msg, r := range want {
			if strings.HasPrefix(d.Message, msg) {
				if d.Range != r || d.Code != "W0331" || d.Severity != severityError {
					t.Errorf("%q at %+v code %v, want %+v W0331", d.Message, d.Range, d.Code, r)
				}
				delete(want, msg)
			}
		}
		if strings.Contains(d.Message, "not crest") || d.Code == "W0300" {
			t.Errorf("raw <CodeShot> body was parsed: %+v", d)
		}
	}
	if len(want) > 0 {
		t.Fatalf("missing diagnostics %v in %+v", want, diags)
	}

	labels := func(text string, pos Position) []string {
		c.change(uri, 2, text)
		var list completionList
		c.request("textDocument/completion", at(uri, pos), &list)
		var out []string
		for _, it := range list.Items {
			out = append(out, it.Label)
		}
		return out
	}
	text := "<p>\n<"
	if got := labels(text, positionAt(text, len(text))); !slices.Equal(got, []string{"f:icon", "CodeShot"}) {
		t.Fatalf("tag completion = %v", got)
	}
	text = "<Code"
	if got := labels(text, positionAt(text, len(text))); !slices.Equal(got, []string{"CodeShot"}) {
		t.Fatalf("tag prefix completion = %v", got)
	}
	text = "<CodeShot alt=\"x\" "
	if got := labels(text, positionAt(text, len(text))); !slices.Equal(got, []string{"lang", "theme", "format"}) {
		t.Fatalf("attribute completion = %v", got)
	}
	text = "<CodeShot format=\""
	if got := labels(text, positionAt(text, len(text))); !slices.Equal(got, []string{"png"}) {
		t.Fatalf("enum completion = %v", got)
	}
	text = "<f:icon s"
	if got := labels(text, positionAt(text, len(text))); !slices.Equal(got, []string{"size"}) {
		t.Fatalf("attribute prefix completion = %v", got)
	}
	text = "<f:icon name={v.Name"
	if got := labels(text, positionAt(text, len(text))); len(got) != 0 {
		t.Fatalf("completion inside an expression offered elements: %v", got)
	}

	c.change(uri, 3, pluginPage)
	var h hoverResult
	c.request("textDocument/hover", at(uri, posOf(t, pluginPage, "CodeShot", 3)), &h)
	if !strings.Contains(h.Contents.Value, "**<CodeShot>** — Renders a code snippet") || !strings.Contains(h.Contents.Value, "`lang` string, required") || *h.Range != rangeOf(t, pluginPage, "CodeShot") {
		t.Fatalf("tag hover = %+v", h)
	}
	c.request("textDocument/hover", at(uri, posOf(t, pluginPage, "size", 1)), &h)
	if !strings.Contains(h.Contents.Value, "`size` int, default `20` — width and height in pixels") {
		t.Fatalf("attribute hover = %+v", h)
	}
	var none any
	c.request("textDocument/hover", at(uri, posOf(t, pluginPage, "Name", 1)), &none)
	if none != nil {
		t.Fatalf("hover without gopls = %v", none)
	}
	c.shutdown()
}

func TestGoplsMissingDegrades(t *testing.T) {
	dir, uri := viewDir(t)
	c := startServer(t, WithGopls(filepath.Join(dir, "no-such-gopls")))
	c.initialize(dir)
	text := "<p>{v.Name</p>\n"
	c.open(uri, text)
	diags := c.diagnostics(uri, func(d []Diagnostic) bool { return len(d) > 0 })
	if diags[0].Source != "crest" || diags[0].Code != "W0300" {
		t.Fatalf("diagnostics = %+v", diags)
	}
	logged := c.waitFor(func() *message {
		for _, n := range c.notes {
			if n.Method == "window/logMessage" && strings.Contains(string(n.Params), "gopls is not available") {
				return n
			}
		}
		return nil
	}, 0)
	if logged == nil {
		t.Fatal("no log message about gopls")
	}
	c.shutdown()
}

// TestFindsCompilerUnderRoot: with no compiler given, specs come from
// .fletch/bin/compiler under the workspace root.
func TestFindsCompilerUnderRoot(t *testing.T) {
	dir, uri := viewDir(t)
	bin := filepath.Join(dir, ".fletch", "bin", "compiler")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(fakeCompiler(t), bin); err != nil {
		t.Skip("symlinks unavailable:", err)
	}
	c := startServer(t, WithoutGopls())
	c.initialize(dir)
	c.open(uri, "<")
	var list completionList
	c.request("textDocument/completion", at(uri, Position{Character: 1}), &list)
	if len(list.Items) != 1 || list.Items[0].Label != "CodeShot" {
		t.Fatalf("completion = %+v", list.Items)
	}
	c.shutdown()
}
