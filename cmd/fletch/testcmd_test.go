package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDiffEvals(t *testing.T) {
	prev := &evalRun{GoTestPassed: true, Cases: []evalCase{
		{Key: "a", Score: 1, Pass: true}, {Key: "b", Score: 0.9, Pass: true}, {Key: "c", Score: 0.5}, {Key: "gone", Score: 1, Pass: true},
	}}
	cur := evalRun{GoTestPassed: true, Cases: []evalCase{
		{Key: "a", Score: 0.97, Pass: true}, {Key: "b", Score: 0.8, Pass: true}, {Key: "c", Score: 0.9, Pass: true}, {Key: "new", Score: 0.2, Threshold: 0.8},
	}}
	d := diffEvals(prev, cur, 0.05)
	if len(d.Regressed) != 1 || d.Regressed[0].Key != "b" || len(d.Improved) != 1 || d.Improved[0].Key != "c" {
		t.Errorf("moves = %+v %+v", d.Regressed, d.Improved)
	}
	if len(d.Failed) != 1 || d.Failed[0].Key != "new" || len(d.Added) != 1 || len(d.Removed) != 1 || d.Removed[0] != "gone" || d.ok() {
		t.Errorf("diff = %+v", d)
	}
	if first := diffEvals(nil, evalRun{GoTestPassed: true, Cases: []evalCase{{Key: "a", Pass: true}}}, 0.05); !first.ok() || len(first.Added) != 0 {
		t.Errorf("first run = %+v", first)
	}
	if d := diffEvals(nil, evalRun{}, 0); d.ok() {
		t.Error("a failed go test is ok")
	}
}

const evalTestSrc = `//go:build eval

package bot_test

import (
	"context"
	"os"
	"testing"

	"github.com/fletchhq/fletch/ai/eval"
)

func TestGreeting(t *testing.T) {
	answer := "Hello and welcome!"
	if os.Getenv("WORSE") == "1" {
		answer = "Hello."
	}
	eval.Run(t, eval.Func(func(context.Context, string) (string, error) { return answer, nil }), eval.Cases{
		{Name: "greets", Input: "hi", Expect: eval.Contains("hello", "welcome")},
	}, eval.Threshold(0.5))
}
`

func TestTestEvalsSavesAndDiffs(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	app := t.TempDir()
	files := map[string]string{
		"go.mod":           "module example.com/bot\n\ngo 1.27\n\nrequire github.com/fletchhq/fletch/ai v0.2.0\n\nreplace github.com/fletchhq/fletch/ai => " + filepath.ToSlash(filepath.Join(root, "ai")) + "\n",
		"bot.go":           "package bot\n",
		"bot_eval_test.go": evalTestSrc,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(app, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(app)
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "-mod=mod")

	out, errOut, code := runCLI(t, "test", "--evals")
	if code != 0 || !strings.Contains(out, "evals: 1/1 cases passed") || !strings.Contains(out, "baseline: none") {
		t.Fatalf("first run: exit %d\n%s\n%s", code, out, errOut)
	}
	t.Setenv("WORSE", "1")
	out, errOut, code = runCLI(t, "test", "--evals", "--json")
	if code != 1 {
		t.Fatalf("regressed run: exit %d\n%s\n%s", code, out, errOut)
	}
	var res struct {
		OK   bool
		Diff evalDiff
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.OK || len(res.Diff.Regressed) != 1 || res.Diff.Regressed[0].Key != ".:TestGreeting/greets" || res.Diff.Regressed[0].To != 0.5 {
		t.Fatalf("diff = %s (%v)", out, err)
	}
	runs, _ := filepath.Glob(filepath.Join(app, ".fletch", "evals", "*.json"))
	if len(runs) != 2 {
		t.Errorf("runs = %v", runs)
	}
}
