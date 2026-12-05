package compiler

import (
	"bytes"
	"context"
	"encoding/json"
	"go/format"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
)

func crestModuleDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeModule writes a throwaway module that requires the local crest.
func writeModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = "module example.com/app\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/crest v0.0.0\n\nreplace github.com/fletchhq/fletch/crest => " + crestModuleDir(t) + "\n"
	for name, src := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func goCmd(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

const boardGo = `package views

import (
	"context"
	"errors"

	"github.com/fletchhq/fletch/crest/slot"
)

type Task struct {
	ID    int
	Title string
	Done  bool
}

type ToggleTask struct{ ID int }

var Authorized []int

func (in *ToggleTask) Authorize(ctx context.Context) error {
	if in.ID < 0 {
		return errors.New("forbidden")
	}
	Authorized = append(Authorized, in.ID)
	return nil
}

type Board struct {
	Name  string
	Tasks []Task
	Photo string
	Open  slot.Local[bool]
}

func (b *Board) Toggle(ctx context.Context, in *ToggleTask) error {
	for i := range b.Tasks {
		if b.Tasks[i].ID == in.ID {
			b.Tasks[i].Done = !b.Tasks[i].Done
		}
	}
	return nil
}

func (b *Board) Rename(ctx context.Context) error { b.Name += "!"; return nil }
`

const boardCrest = `<section class="board">
  <h1 on:click={b.Rename}>{b.Name}</h1>
  <button on:click={$open = !$open}>menu</button>
  <nav show={$open}>menu</nav>
  <ul>
    {for _, t := range b.Tasks key t.ID}
      <li class="row" class:done={t.Done}>
        <input type="checkbox" checked={t.Done} on:change={b.Toggle(ToggleTask{ID: t.ID})}>
        {if t.Done}<s>{t.Title}</s>{else}<span>{t.Title}</span>{/if}
      </li>
    {/for}
  </ul>
  <CodeShot lang="go" alt="hello">
    func main() {
        fmt.Println("hello, {fletch}") // <b>raw</b>
    }
  </CodeShot>
  <Avatar src="/static/me.png" />
  <Avatar src={b.Photo} size={64} />
</section>
`

const boardTest = `package views

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/crest/slot"
)

func newBoard() *Board {
	return &Board{Name: "Launch <week>", Photo: "/u/1.png", Tasks: []Task{{1, "Write ADR", true}, {2, "Ship", false}}}
}

var liveOnly = regexp.MustCompile(` + "`" + `<!--/?f\w*-->| data-f[\w-]*="[^"]*"` + "`" + `)

func TestRender(t *testing.T) {
	b := newBoard()
	ctx := crest.WithAssetResolver(context.Background(), crest.AssetResolverFunc(func(l string) string { return "/assets/" + strings.TrimPrefix(l, "gen/") }))
	var out bytes.Buffer
	if err := b.Render(ctx, &out); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	for _, want := range []string{
		"<h1>Launch &lt;week&gt;</h1>",
		"<nav hidden>menu</nav>",
		` + "`" + `<li class="row done">` + "`" + `,
		` + "`" + `<input type="checkbox" checked>` + "`" + `,
		"<s>Write ADR</s>",
		"<span>Ship</span>",
		` + "`" + `<img class="avatar" src="/static/me.png" width="48" height="48">` + "`" + `,
		` + "`" + `<img src="/u/1.png" width="64">` + "`" + `,
		` + "`" + `alt="hello" loading="lazy" src="/assets/codeshot.` + "`" + `,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %q in\n%s", want, html)
		}
	}
	if strings.Contains(html, "data-f") || strings.Contains(html, "<!--f") {
		t.Errorf("plain Render leaked live markup:\n%s", html)
	}

	var live bytes.Buffer
	tr := slot.NewTrack(ctx)
	tr.MarkAll()
	r := b.RenderSlots(tr)
	slot.WriteHTML(&live, &r)
	if got := liveOnly.ReplaceAllString(live.String(), ""); got != html {
		t.Errorf("anchored HTML differs from Render once anchors are removed:\n%s\n---\n%s", got, html)
	}
}

func TestRenderSlots(t *testing.T) {
	b := newBoard()
	r := b.RenderSlots(nil)
	if r.Fingerprint == "" || len(r.Statics) != len(r.Kinds)+1 {
		t.Fatalf("template = %+v", r.Template)
	}
	if r.Signals[0] != false {
		t.Fatalf("signals = %v", r.Signals)
	}
	list := r.Dynamic[3].(*slot.Keyed)
	if len(list.Items) != 2 || list.Items[1].Key != "2" || list.Items[1].Dynamic[2] != "3.k2.h0" {
		t.Fatalf("list = %+v", list.Items)
	}

	if err := r.Handlers["3.k2.h0"](context.Background()); err != nil {
		t.Fatal(err)
	}
	if !b.Tasks[1].Done || len(Authorized) != 1 || Authorized[0] != 2 {
		t.Fatalf("Toggle via handler ref: tasks=%+v authorized=%v", b.Tasks, Authorized)
	}
	if err := r.Handlers["h0"](context.Background()); err != nil || b.Name != "Launch <week>!" {
		t.Fatalf("Rename: %v %q", err, b.Name)
	}

	tr := slot.NewTrack(context.Background())
	tr.Mark("Name")
	part := b.RenderSlots(tr)
	if _, ok := part.Dynamic[1]; !ok {
		t.Fatal("dirty Name slot was skipped")
	}
	if _, ok := part.Dynamic[3]; ok {
		t.Fatal("clean Tasks list was re-evaluated")
	}
}
`

const avatarRT = `package avatarrt

import (
	"context"
	"io"
	"strconv"

	"github.com/fletchhq/fletch/crest"
)

func Img(ctx context.Context, src string, size int) crest.Component {
	return crest.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		_, err := io.WriteString(w, ` + "`<img src=\"`" + `+crest.EscapeHTML(src)+` + "`\" width=\"`" + `+strconv.Itoa(size)+` + "`\">`" + `)
		return err
	})
}
`

func newTestCompiler(t *testing.T, builds *atomic.Int32, cacheDir string) *Compiler {
	t.Helper()

	return New(
		WithPlugins(codeShot{builds: builds}, avatar{}),
		WithSink(plugin.DirSink(filepath.Join(filepath.Dir(cacheDir), "assets"), "/assets")),
		WithCache(plugin.FileCache(cacheDir)),
	)
}

// TestGeneratedCodeBuildsAndRuns compiles a template that uses expressions,
// control flow, keyed loops, class:, on:, show=, a RawBody plugin, and a
// StaticOrRuntime plugin, then runs go test on the generated package.
func TestGeneratedCodeBuildsAndRuns(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/board.go":       boardGo,
		"views/board.crest":    boardCrest,
		"views/board_test.go":  boardTest,
		"avatarrt/avatarrt.go": avatarRT,
	})
	var builds atomic.Int32
	c := newTestCompiler(t, &builds, filepath.Join(mod, ".crest", "cache"))
	diags, err := c.Generate(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(diags) {
		t.Fatalf("Generate: %v %+v", err, diags)
	}
	code, err := os.ReadFile(filepath.Join(mod, "views", "board_crest.go"))
	if err != nil {
		t.Fatal(err)
	}
	if formatted, _ := format.Source(code); !bytes.Equal(formatted, code) {
		t.Error("generated code is not gofmt-clean")
	}
	if !bytes.HasPrefix(code, []byte("// Code generated by crest from board.crest. DO NOT EDIT.")) {
		t.Errorf("header: %s", code[:80])
	}
	out := goCmd(t, mod, "test", "-count=1", "./...")
	if !strings.Contains(out, "ok  \texample.com/app/views") {
		t.Fatalf("go test output:\n%s", out)
	}
	t.Logf("generated package tests:\n%s", out)
}

const shotGo = "package views\n\ntype Page struct{ Theme string }\n"

const shotCrest = `<article>
<CodeShot lang="go">
	package main // {not an expression} <i>not a tag</i>
</CodeShot>
</article>
`

func TestRawBodyPluginCachesAndIsDeterministic(t *testing.T) {
	mod := writeModule(t, map[string]string{"views/page.go": shotGo, "views/page.crest": shotCrest})
	cache := filepath.Join(mod, ".crest", "cache")
	var builds atomic.Int32

	first, err := newTestCompiler(t, &builds, cache).CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(first[0].Diagnostics) {
		t.Fatalf("%v %+v", err, first[0].Diagnostics)
	}
	if builds.Load() != 1 || len(first[0].Assets) != 1 {
		t.Fatalf("builds = %d, assets = %+v", builds.Load(), first[0].Assets)
	}
	ref := first[0].Assets[0]
	if !regexp.MustCompile(`^gen/codeshot\.[0-9a-f]{8}\.png$`).MatchString(ref.Logical) {
		t.Fatalf("logical = %q", ref.Logical)
	}
	if !bytes.Contains(first[0].Code, []byte(`crest.AssetURL(ctx, "`+ref.Logical+`")`)) {
		t.Fatalf("generated code does not resolve the asset at render time:\n%s", first[0].Code)
	}
	if _, err := os.Stat(filepath.Join(mod, ".crest", "assets", strings.TrimPrefix(ref.Logical, "gen/"))); err != nil {
		t.Fatal(err)
	}

	second, err := newTestCompiler(t, &builds, cache).CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 1 {
		t.Fatalf("a fresh compiler rebuilt the snippet: builds = %d", builds.Load())
	}
	if !bytes.Equal(first[0].Code, second[0].Code) || second[0].Assets[0] != ref {
		t.Fatal("output differs between cold and warm builds")
	}

	cold := filepath.Join(t.TempDir(), "cache")
	third, err := newTestCompiler(t, &builds, cold).CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	if builds.Load() != 2 || third[0].Assets[0].Hash != ref.Hash {
		t.Fatalf("cold rebuild: builds = %d, hash %s vs %s", builds.Load(), third[0].Assets[0].Hash, ref.Hash)
	}
}

func TestStaticOrRuntimeEmitsRuntimeCall(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/profile.go":    "package views\n\ntype Profile struct{ Photo string }\n",
		"views/profile.crest": "<div><Avatar src={p.Photo} size={32} /><Avatar src=\"/a.png\" /></div>\n",
	})
	outs, err := New(WithPlugins(avatar{})).CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(outs[0].Diagnostics) {
		t.Fatalf("%v %+v", err, outs[0].Diagnostics)
	}
	code := string(outs[0].Code)
	for _, want := range []string{
		`"example.com/app/avatarrt"`,
		`crestCW.Component(ctx, avatarrt.Img(ctx, p.Photo, 32))`,
		`slot.RenderComponent(crestTrack, crestP0+"0.", avatarrt.Img(ctx, p.Photo, 32))`,
		`<img class=\"avatar\" src=\"/a.png\" width=\"48\" height=\"48\">`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
}

func TestPluginDiagnostics(t *testing.T) {
	src := "<div>\n  <CodeShot lang=\"go\" theme={p.Theme} colour=\"red\">x</CodeShot>\n  <CodeShot format=\"gif\">y</CodeShot>\n  <Avatar src={p.Theme} size=\"big\" />\n</div>\n"
	mod := writeModule(t, map[string]string{"views/page.go": shotGo, "views/page.crest": src})
	var builds atomic.Int32
	outs, err := newTestCompiler(t, &builds, filepath.Join(mod, "cache")).CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(mod, "views", "page.crest")
	type key struct {
		code      string
		line, col int
	}
	got := map[key]plugin.Diagnostic{}
	for _, d := range outs[0].Diagnostics {
		if d.File != file || d.Severity != plugin.SeverityError {
			t.Errorf("diagnostic %+v", d)
		}
		got[key{d.Code, d.Line, d.Col}] = d
	}
	for k, msg := range map[key]string{
		{"W0332", 2, 30}: "attribute theme of <CodeShot> must be a constant",
		{"W0331", 2, 39}: `unknown attribute "colour" on <CodeShot>`,
		{"W0331", 3, 3}:  `<CodeShot> is missing required attribute "lang"`,
		{"W0331", 3, 21}: "attribute format of <CodeShot> must be one of png, svg, got \"gif\"",
		{"W0331", 4, 31}: "attribute size of <Avatar> must be an integer",
	} {
		d, ok := got[k]
		if !ok || !strings.Contains(d.Message, msg) {
			t.Errorf("want %v %q, got %+v\nall: %+v", k, msg, d, outs[0].Diagnostics)
		}
	}
	if builds.Load() != 0 || outs[0].Code != nil {
		t.Fatal("plugins must not run, and no code is generated, when validation fails")
	}

	missing := got[key{"W0331", 3, 3}]
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(missing); err != nil {
		t.Fatalf("enc.Encode: %v", err)
	}
	b := bytes.TrimSpace(buf.Bytes())
	want := `{"code":"W0331","severity":"error","file":"` + file + `","line":3,"col":3,"message":"<CodeShot> is missing required attribute \"lang\"","fix":{"kind":"edit","file":"` + file + `","line":3,"col":12,"insert":" lang=\"\""}}`
	if string(b) != want {
		t.Errorf("JSON shape:\n got %s\nwant %s", b, want)
	}
}

func TestPluginTagCollidesWithGoType(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/page.go":    shotGo + "\ntype CodeShot struct{}\n",
		"views/page.crest": "<CodeShot lang=\"go\">x</CodeShot>\n",
	})
	var builds atomic.Int32
	outs, err := newTestCompiler(t, &builds, filepath.Join(mod, "cache")).CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	d := outs[0].Diagnostics
	if len(d) != 1 || d[0].Code != "W0330" || d[0].Line != 1 || d[0].Col != 1 || !strings.Contains(d[0].Message, "page.go:5:6") {
		t.Fatalf("diagnostics = %+v", d)
	}
}

func TestTemplateDiagnostics(t *testing.T) {
	src := "<p>{b.Name</p>\n<p>{$missing}</p>\n<button on:click={b.Save; b.Load}>x</button>\n{for _, t := range b.Items}{t}{/for}\n"
	mod := writeModule(t, map[string]string{"views/board.go": "package views\n\ntype Board struct{ Name string; Items []string }\n", "views/board.crest": src})
	outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, d := range outs[0].Diagnostics {
		codes = append(codes, d.Code+"@"+strings.TrimPrefix(d.File, mod+"/")+":"+strconv.Itoa(d.Line)+":"+strconv.Itoa(d.Col))
	}
	joined := strings.Join(codes, " ")
	for _, want := range []string{"W0300@views/board.crest:1:4", "W0303@views/board.crest:2:5", "W0304@views/board.crest:3:19", "W0310@views/board.crest:4:1"} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %s in %s", want, joined)
		}
	}
}

func TestCompileDirIgnoresCacheDir(t *testing.T) {
	mod := writeModule(t, map[string]string{".crest/cache/x": "", "views/x.go": "package views\n"})
	outs, err := New().CompileDir(context.Background(), mod)
	if err != nil || len(outs) != 0 {
		t.Fatalf("outs = %v, err = %v", outs, err)
	}
}

func TestSourceMap(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/greet.go":    "package views\n\ntype Greet struct{ Name string }\n",
		"views/greet.crest": "<h1 class=\"text-xl\">\n  Hello, {g.Name}\n</h1>\n",
	})
	outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(outs[0].Diagnostics) {
		t.Fatalf("%v %+v", err, outs[0].Diagnostics)
	}
	m := outs[0].Map
	line, _, ok := m.GoPos(2, 11)
	if !ok {
		t.Fatalf("no Go position for greet.crest:2:11 in %+v", m.Mappings)
	}
	goLine := strings.Split(string(outs[0].Code), "\n")[line-1]
	if !strings.Contains(goLine, "g.Name") {
		t.Fatalf("Go line %d is %q", line, goLine)
	}
	back, ok := m.CrestPos(line)
	if !ok || back.Line != 2 || back.Col != 11 {
		t.Fatalf("CrestPos(%d) = %v", line, back)
	}
	if bytes.Contains(outs[0].Code, []byte("crest:")) {
		t.Fatal("markers left in output")
	}
}

func TestTableRowsGetTbody(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/grid.go":    "package views\n\ntype Row struct{ ID int; Name string }\n\ntype Grid struct{ Rows []Row; Ok bool }\n",
		"views/grid.crest": "<table>{for _, r := range g.Rows key r.ID}<tr><td>{r.Name}</td></tr>{/for}</table>\n<table><tbody>{for _, r := range g.Rows key r.ID}<tr><td>{r.Name}</td></tr>{/for}</tbody></table>\n<table>{if g.Ok}<tr><td>ok</td></tr>{/if}</table>\n",
	})
	outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(outs[0].Diagnostics) {
		t.Fatalf("%v %+v", err, outs[0].Diagnostics)
	}
	code := string(outs[0].Code)
	for _, want := range []string{
		`"<table><tbody><!--f0-->"`,
		`"<!--/f0--></tbody></table>\n<table><tbody><!--f1-->"`,
		`"<!--/f1--></tbody></table>\n<table><tbody><!--f2-->"`,
		`"<!--/f2--></tbody></table>\n"`,
		`crestCW.Raw("<table><tbody>")`,
	} {
		if !strings.Contains(code, want) {
			t.Errorf("missing %s in\n%s", want, code)
		}
	}
	if strings.Contains(code, "<tbody><tbody>") {
		t.Errorf("explicit <tbody> was wrapped again:\n%s", code)
	}
}

func TestActionInputWithoutAuthorizeFailsBuild(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/list.go": `package views

import "context"

type Pick struct{ ID int }

type List struct{ IDs []int }

func (l *List) Choose(ctx context.Context, in *Pick) error { return nil }
`,
		"views/list.crest": "<ul>{for _, id := range l.IDs key id}<li on:click={l.Choose(Pick{ID: id})}>{id}</li>{/for}</ul>\n",
	})
	diags, err := New().Generate(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(diags) {
		t.Fatalf("Generate: %v %+v", err, diags)
	}
	cmd := exec.Command("go", "build", "./...")
	cmd.Dir = mod
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0", "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "does not implement slot.Authorizer (missing method Authorize)") {
		t.Fatalf("want a build error for the missing Authorize, got err=%v\n%s", err, out)
	}
}

func TestForKeyedByIndexBuilds(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/mail.go":    "package views\n\ntype Mail struct{ Messages []string }\n",
		"views/mail.crest": "<div>{for i, msg := range m.Messages key i}<p>{msg}</p>{/for}</div>\n",
	})
	diags, err := New().Generate(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(diags) {
		t.Fatalf("Generate: %v %+v", err, diags)
	}
	goCmd(t, mod, "build", "./...")
}
