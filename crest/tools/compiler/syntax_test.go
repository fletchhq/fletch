package compiler

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
)

const taskBoardGo = `package views

import (
	"context"
	"errors"

	"github.com/fletchhq/fletch/crest"
	"github.com/fletchhq/fletch/crest/slot"
)

type Card struct {
	Title    string
	Header   crest.Component
	Children crest.Component
}

type Task struct {
	ID    int64
	Title string
	Done  bool
}

type TaskBoard struct {
	ID     int64
	Name   string
	Count  int
	Tasks  []Task
	Added  []AddTask
	Open   slot.Local[bool]
	Saving slot.Shared[bool]
	Draft  slot.Local[string]
	Notify slot.Local[bool]
}

type AddTask struct {
	BoardID int64  ` + "`live:\"from=ID\"`" + `
	Title   string ` + "`form:\"title\" validate:\"required,max=20\"`" + `
	Points  int    ` + "`form:\"points\" validate:\"omitempty,min=1,max=5\"`" + `
	Urgent  bool   ` + "`form:\"urgent\"`" + `
	Note    string
}

type Rename struct {
	Name string ` + "`form:\"name\" validate:\"required\"`" + `
}

func (in *Rename) Authorize(ctx context.Context) error { return nil }

type RenamePage struct{ Name string }

func (p *RenamePage) Rename(ctx context.Context, in *Rename) error { p.Name = in.Name; return nil }

func (in *AddTask) Authorize(ctx context.Context) error {
	if in.BoardID == 0 {
		return errors.New("forbidden")
	}
	return nil
}

func (b *TaskBoard) Add(ctx context.Context, in *AddTask) error {
	b.Added = append(b.Added, *in)
	b.Tasks = append(b.Tasks, Task{ID: int64(len(b.Tasks) + 1), Title: in.Title})
	b.Saving.Set(false)
	b.Draft.Set("")
	return nil
}

func (b *TaskBoard) Bump(ctx context.Context) error { b.Count++; return nil }

type Static struct{}

type Greeting struct{ Name string }
`

const cardCrest = `<article class="card"><header><slot name="header"><h2>{c.Title}</h2></slot></header><div class="body"><slot /></div></article>`

const taskBoardCrest = `<section>
  <h1>{b.Name}</h1>
  <span>{b.Count}</span>
  <Card title="Tasks">
    <slot:header><h2 on:click={b.Bump}>Board {b.Name}</h2></slot:header>
    <ul>{for _, t := range b.Tasks key t.ID}<li class:done={t.Done}>{t.Title}</li>{/for}</ul>
  </Card>
  <Card title="Empty"></Card>
  <dialog show={$open} on:keydown.escape={$open = false}>
    <form on:submit={$saving = true; b.Add}>
      <input name="title" bind:value={$draft}>
      <input name="points">
      <input type="checkbox" name="urgent" bind:checked={$notify}>
      <span text={$draft}></span>
      <button disabled={$saving} class:busy={$saving}>Add</button>
    </form>
  </dialog>
</section>
`

const taskBoardTest = `package views

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/slot"
)

var liveOnly = regexp.MustCompile(` + "`" + `<!--/?f\w*-->| data-f[\w-]*="[^"]*"` + "`" + `)

func newBoard() *TaskBoard {
	b := &TaskBoard{ID: 7, Name: "Launch", Tasks: []Task{{1, "Write ADR", true}}}
	b.Draft.Set("Fix <login>")
	return b
}

func TestPlainRender(t *testing.T) {
	var out bytes.Buffer
	if err := newBoard().Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	for _, want := range []string{
		` + "`" + `<article class="card"><header><h2>Board Launch</h2></header><div class="body">` + "`" + `,
		` + "`" + `<ul><li class="done">Write ADR</li></ul>` + "`" + `,
		` + "`" + `<article class="card"><header><h2>Empty</h2></header><div class="body"></div></article>` + "`" + `,
		` + "`" + `<dialog hidden>` + "`" + `,
		` + "`" + `<input name="title" value="Fix &lt;login&gt;">` + "`" + `,
		` + "`" + `<input type="checkbox" name="urgent">` + "`" + `,
		` + "`" + `<span>Fix &lt;login&gt;</span>` + "`" + `,
		` + "`" + `<button class="">Add</button>` + "`" + `,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s in\n%s", want, html)
		}
	}

	var live bytes.Buffer
	r := newBoard().RenderSlots(nil)
	slot.WriteHTML(&live, &r)
	if got := liveOnly.ReplaceAllString(live.String(), ""); got != html {
		t.Errorf("anchored HTML differs from Render once anchors are removed:\n%s\n---\n%s", got, html)
	}
}

func liveHTML(b *TaskBoard) (string, slot.Rendered) {
	var out bytes.Buffer
	r := b.RenderSlots(nil)
	slot.WriteHTML(&out, &r)
	return out.String(), r
}

func TestClientBindings(t *testing.T) {
	html, _ := liveHTML(newBoard())
	for _, want := range []string{
		` + "`" + `data-f-keydown-op="[[&#34;c&#34;,false],[&#34;s&#34;,0]]" data-f-keydown-mod="escape"` + "`" + `,
		` + "`" + `data-f-submit-op="[[&#34;c&#34;,true],[&#34;s&#34;,1]]"` + "`" + `,
		` + "`" + `data-f-bind="{&#34;value&#34;:2}"` + "`" + `,
		` + "`" + `data-f-bind="{&#34;checked&#34;:3}"` + "`" + `,
		` + "`" + `<span data-f-text="[[&#34;g&#34;,2]]"><!--f` + "`" + `,
		` + "`" + `data-f-attr="{&#34;class:busy&#34;:[[&#34;g&#34;,1]],&#34;disabled&#34;:[[&#34;g&#34;,1]]}"` + "`" + `,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s in\n%s", want, html)
		}
	}
}

func TestComponentHandlersAreQualified(t *testing.T) {
	b := newBoard()
	html, r := liveHTML(b)
	if !strings.Contains(html, ` + "`" + `data-f-click="2.0.h0"` + "`" + `) {
		t.Fatalf("header handler ref not qualified by its component path:\n%s", html)
	}
	h, ok := r.Handlers["2.0.h0"]
	if !ok {
		t.Fatalf("handlers = %v", keys(r.Handlers))
	}
	if err := h(context.Background()); err != nil || b.Count != 1 {
		t.Fatalf("Bump: %v count=%d", err, b.Count)
	}
}

func keys(m map[string]slot.Handler) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

var submitRE = regexp.MustCompile(` + "`" + `data-f-submit="([^"]+)"` + "`" + `)

func submit(t *testing.T, b *TaskBoard, form url.Values) error {
	t.Helper()
	html, r := liveHTML(b)
	m := submitRE.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no submit ref in\n%s", html)
	}
	return r.Handlers[m[1]](slot.WithForm(context.Background(), form))
}

func TestFormSubmitBindsInput(t *testing.T) {
	b := newBoard()
	b.Saving.Set(true)
	err := submit(t, b, url.Values{"title": {"Fix login"}, "points": {"3"}, "urgent": {"on"}, "Note": {"ignored"}})
	if err != nil {
		t.Fatal(err)
	}
	want := AddTask{BoardID: 7, Title: "Fix login", Points: 3, Urgent: true}
	if len(b.Added) != 1 || b.Added[0] != want || b.Saving.Get() {
		t.Fatalf("added = %+v saving=%v", b.Added, b.Saving.Get())
	}
}

func TestFormSubmitValidation(t *testing.T) {
	for _, tc := range []struct {
		form  url.Values
		field string
		msg   string
	}{
		{url.Values{}, "title", "is required"},
		{url.Values{"title": {strings.Repeat("é", 21)}}, "title", "must be at most 20 characters"},
		{url.Values{"title": {"ok"}, "points": {"9"}}, "points", "must be at most 5"},
		{url.Values{"title": {"ok"}, "points": {"x"}}, "points", "must be an integer"},
	} {
		b := newBoard()
		err := submit(t, b, tc.form)
		var fe *slot.FieldError
		if !errors.As(err, &fe) || fe.Field != tc.field || fe.Msg != tc.msg {
			t.Errorf("%v: err = %v, want %s %s", tc.form, err, tc.field, tc.msg)
		}
		if len(b.Added) != 0 {
			t.Errorf("%v: action ran after a validation error", tc.form)
		}
	}
	b := newBoard()
	b.ID = 0
	if err := submit(t, b, url.Values{"title": {"ok"}}); err == nil || err.Error() != "forbidden" || len(b.Added) != 0 {
		t.Fatalf("Authorize did not stop the action: %v", err)
	}
}

func TestSignalRefs(t *testing.T) {
	b := newBoard()
	refs := b.CrestSignals()
	if len(refs) != 4 || refs[2] != any(&b.Draft) {
		t.Fatalf("CrestSignals = %v", refs)
	}
}

func TestFastPathAllocations(t *testing.T) {
	ctx := context.Background()
	if n := testing.AllocsPerRun(100, func() { Static{}.Render(ctx, io.Discard) }); n != 0 {
		t.Errorf("static Render allocates %v times", n)
	}
	if n := testing.AllocsPerRun(100, func() { Static{}.RenderSlots(nil) }); n != 0 {
		t.Errorf("static RenderSlots allocates %v times", n)
	}
	g := Greeting{Name: "Ada"}
	if n := testing.AllocsPerRun(100, func() { g.Render(ctx, io.Discard) }); n != 0 {
		t.Errorf("text-only Render allocates %v times", n)
	}
}
`

// TestFullSyntaxBuildsAndRuns compiles components with props and named
// slots, a form with bind:, text=, show=, signal attributes, an event
// modifier, and an optimistic submit bound to a typed input, then runs go
// test on the generated package.
func TestFullSyntaxBuildsAndRuns(t *testing.T) {
	mod := writeModule(t, map[string]string{
		"views/board.go":          taskBoardGo,
		"views/card.crest":        cardCrest,
		"views/task_board.crest":  taskBoardCrest,
		"views/static.crest":      `<p class="x">hello</p>`,
		"views/greeting.crest":    `<h1>Hello, {g.Name}</h1>`,
		"views/rename_page.crest": `<form on:submit={p.Rename}><input name="name"></form>`,
		"views/board_test.go":     taskBoardTest,
	})
	diags, err := New().Generate(context.Background(), filepath.Join(mod, "views"))
	if err != nil || HasErrors(diags) {
		t.Fatalf("Generate: %v %+v", err, diags)
	}
	out := goCmd(t, mod, "test", "-count=1", "./...")
	if !strings.Contains(out, "ok  \texample.com/app/views") {
		t.Fatalf("go test output:\n%s", out)
	}
}

func compileOne(t *testing.T, goSrc, crestName, crestSrc string) []plugin.Diagnostic {
	t.Helper()
	mod := writeModule(t, map[string]string{"views/board.go": goSrc, "views/" + crestName: crestSrc})
	outs, err := New().CompileDir(context.Background(), filepath.Join(mod, "views"))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range outs {
		if filepath.Base(o.Source) == crestName {
			return o.Diagnostics
		}
	}
	t.Fatalf("no output for %s", crestName)
	return nil
}

func findDiag(diags []plugin.Diagnostic, code string) *plugin.Diagnostic {
	for i := range diags {
		if diags[i].Code == code {
			return &diags[i]
		}
	}
	return nil
}

func TestSyntaxDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name, src, code, msg string
		line, col            int
	}{
		{"unknown form field", "<form on:submit={b.Add}>\n  <input name=\"titel\">\n</form>", "W0302",
			`form field "titel" is not a field of views.AddTask (submit handler b.Add); known fields: title, points, urgent`, 2, 10},
		{"unknown modifier", `<div on:keydown.esc={$open = false}></div>`, "W0311", `unknown event modifier "esc"`, 1, 6},
		{"unknown prop", `<Card titel="x"></Card>`, "W0308", "prop titel: Titel is not a field of Card; fields: Title, Header, Children", 1, 7},
		{"unknown named slot", `<Card><slot:footer>x</slot:footer></Card>`, "W0308", "slot footer: Footer is not a field of Card", 1, 7},
		{"outlet without field", `<slot name="footer" />`, "W0308", "<slot> renders TaskBoard.Footer, which is not a field", 1, 1},
		{"bind needs a signal", `<input bind:value={$open && $saving}>`, "W0309", "bind: needs a single signal", 1, 20},
		{"bind property", `<input bind:hidden={$open}>`, "W0309", "bind: supports value and checked", 1, 8},
		{"duplicate event", `<div on:click={b.Bump} on:click={b.Bump}></div>`, "W0304", "more than one on:click handler", 1, 24},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := compileOne(t, taskBoardGo, "task_board.crest", tc.src)
			d := findDiag(diags, tc.code)
			if d == nil || !strings.Contains(d.Message, tc.msg) || d.Line != tc.line || d.Col != tc.col {
				t.Fatalf("want %s %d:%d %q, got %+v", tc.code, tc.line, tc.col, tc.msg, diags)
			}
		})
	}
}

func TestUnknownFormFieldFix(t *testing.T) {
	diags := compileOne(t, taskBoardGo, "task_board.crest", "<form on:submit={b.Add}><input name=\"titel\"></form>")
	d := findDiag(diags, "W0302")
	if d == nil || d.Fix == nil || d.Fix.Kind != "edit" || d.Fix.Replace != `name="titel"` || d.Fix.With != `name="title"` {
		t.Fatalf("W0302 fix = %+v", d)
	}
}

func TestUnsupportedInputField(t *testing.T) {
	src := strings.Replace(taskBoardGo, "Urgent  bool   `form:\"urgent\"`", "Urgent  []int  `form:\"urgent\"`", 1)
	diags := compileOne(t, src, "task_board.crest", `<form on:submit={b.Add}></form>`)
	if d := findDiag(diags, "W0312"); d == nil || !strings.Contains(d.Message, "AddTask.Urgent has type []int") {
		t.Fatalf("diags = %+v", diags)
	}
}
