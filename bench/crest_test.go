package bench

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/crest/plugin"
	"github.com/fletchhq/fletch/crest/tools/compiler"
)

const views = 50

const viewGoHead = `package views

import (
	"context"

	"github.com/fletchhq/fletch/crest/slot"
)

type Task struct {
	ID       int64
	Title    string
	Done     bool
	Assignee string
	DueOn    string
}

type ToggleTask struct{ ID int64 }

func (in *ToggleTask) Authorize(ctx context.Context) error { return nil }
`

const viewGoType = `
type View%[1]s struct {
	Name   string
	Notice string
	Tasks  []Task
	Open   slot.Local[bool]
	Saving slot.Shared[bool]
	Draft  slot.Local[string]
}

func (b *View%[1]s) DoneCount() int {
	n := 0
	for _, t := range b.Tasks {
		if t.Done {
			n++
		}
	}
	return n
}

func (b *View%[1]s) Toggle(ctx context.Context, in *ToggleTask) error {
	for i := range b.Tasks {
		if b.Tasks[i].ID == in.ID {
			b.Tasks[i].Done = !b.Tasks[i].Done
		}
	}
	return nil
}

func (b *View%[1]s) Add(ctx context.Context) error {
	b.Tasks = append(b.Tasks, Task{ID: int64(len(b.Tasks) + 1), Title: b.Draft.Get()})
	b.Saving.Set(false)
	return nil
}
`

const viewCrest = `<main class="board">
  <header class="board-head">
    <h1>{b.Name}</h1>
    <p class="count">{b.DoneCount()} of {len(b.Tasks)} done</p>
    <button class="primary" on:click={$open = true}>New task</button>
  </header>
  {if b.Notice != ""}<p class="notice">{b.Notice}</p>{/if}
  <ul class="tasks">
    {for _, t := range b.Tasks key t.ID}
      <li class:done={t.Done}>
        <input type="checkbox" checked={t.Done} on:change={b.Toggle(ToggleTask{ID: t.ID})}>
        <span class="title" on:click={b.Toggle(ToggleTask{ID: t.ID})}>{t.Title}</span>
        {if t.Assignee != ""}<span class="assignee">@{t.Assignee}</span>{/if}
        {if t.DueOn != ""}<span class="due">{t.DueOn}</span>{/if}
      </li>
    {/for}
  </ul>
  <dialog show={$open} on:keydown.escape={$open = false}>
    <form on:submit={$saving = true; b.Add}>
      <label>New task <input name="title" bind:value={$draft} placeholder="Fix login"></label>
      <button class="primary" disabled={$saving}>Add task</button>
      <button type="button" on:click={$open = false}>Cancel</button>
    </form>
  </dialog>
</main>
`

func writeViews(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	var goSrc strings.Builder
	goSrc.WriteString(viewGoHead)
	for i := 1; i <= views; i++ {
		fmt.Fprintf(&goSrc, viewGoType, fmt.Sprintf("%02d", i))
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("view_%02d.crest", i)), []byte(viewCrest), 0o644); err != nil {
			tb.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "views.go"), []byte(goSrc.String()), 0o644); err != nil {
		tb.Fatal(err)
	}
	return dir
}

func BenchmarkCrestGen50Views(b *testing.B) {
	dir := writeViews(b)
	c := compiler.New(
		compiler.WithSink(plugin.DirSink(filepath.Join(b.TempDir(), "assets"), "/assets")),
		compiler.WithCache(plugin.FileCache(filepath.Join(b.TempDir(), "cache"))),
	)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		diags, err := c.Generate(context.Background(), dir)
		if err != nil {
			b.Fatal(err)
		}
		if compiler.HasErrors(diags) {
			b.Fatalf("diagnostics: %v", diags)
		}
	}
	b.StopTimer()
	b.ReportMetric(b.Elapsed().Seconds()*1000/float64(b.N), "ms/op")
	if got, _ := filepath.Glob(filepath.Join(dir, "*_crest.go")); len(got) != views {
		b.Fatalf("generated %d files, want %d", len(got), views)
	}
}

const binarySizeBudget = 25 << 20

func taskFlowBinarySize(tb testing.TB) int64 {
	tb.Helper()
	out := filepath.Join(tb.TempDir(), "taskflow")
	cmd := exec.Command("go", "build", "-trimpath", "-ldflags=-s -w", "-o", out, "./cmd/taskflow")
	cmd.Dir = filepath.Join("..", "examples", "taskflow")
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		tb.Fatalf("go build: %v\n%s", err, buf.String())
	}
	fi, err := os.Stat(out)
	if err != nil {
		tb.Fatal(err)
	}
	return fi.Size()
}

// TestTaskFlowReleaseBinarySize builds the release binary, which takes
// seconds, so it runs only when FLETCH_BENCH_BINSIZE is set.
func TestTaskFlowReleaseBinarySize(t *testing.T) {
	if os.Getenv("FLETCH_BENCH_BINSIZE") == "" {
		t.Skip("set FLETCH_BENCH_BINSIZE=1 to build the release binary")
	}
	n := taskFlowBinarySize(t)
	t.Logf("taskflow release binary: %d bytes (%.2f MiB, budget %d MiB)", n, float64(n)/(1<<20), binarySizeBudget>>20)
	if n > binarySizeBudget {
		t.Fatalf("release binary is %d bytes, over the %d-byte budget", n, binarySizeBudget)
	}
}

func BenchmarkTaskFlowReleaseBinarySize(b *testing.B) {
	var n int64
	for b.Loop() {
		n = taskFlowBinarySize(b)
	}
	b.ReportMetric(float64(n)/(1<<20), "MiB")
}
