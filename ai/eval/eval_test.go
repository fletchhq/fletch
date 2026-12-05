package eval_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/ai/aitest"
	"github.com/fletchhq/fletch/ai/eval"
)

var ctx = context.Background()

func echo(prefix string) eval.Target {
	return eval.Func(func(_ context.Context, in string) (string, error) { return prefix + in, nil })
}

func TestEvaluateDeterministic(t *testing.T) {
	rep, err := eval.Evaluate(ctx, echo("Refunds: "), eval.Cases{
		{Name: "both", Input: "30-day policy", Expect: eval.Contains("refunds", "30-DAY")},
		{Input: "nothing", Expect: eval.Contains("refunds", "store credit")},
		{Input: "x", Expect: eval.CheckFunc(func(out string) eval.Score { return eval.Score{Value: float64(len(out)) / 100} })},
	}, eval.Threshold(0.5))
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Cases
	if c[0].Name != "both" || c[0].Score != 1 || !c[0].Pass {
		t.Errorf("case 1 = %+v", c[0])
	}
	if c[1].Name != "case_2" || c[1].Score != 0.5 || !c[1].Pass || !strings.Contains(c[1].Attempts[0].Reason, "store credit") {
		t.Errorf("case 2 = %+v", c[1])
	}
	if c[2].Pass || c[2].Score != 0.1 {
		t.Errorf("case 3 = %+v", c[2])
	}
	if rep.Passed() {
		t.Error("report passed with a failing case")
	}
}

func TestEvaluateJudgeRepeatAndErrors(t *testing.T) {
	judge := aitest.NewModel(
		aitest.Object(map[string]any{"score": 1, "reason": "cites policy"}),
		aitest.Object(map[string]any{"score": 0.4, "reason": "vague"}),
	)
	calls := 0
	target := eval.Func(func(context.Context, string) (string, error) {
		calls++
		if calls == 3 {
			return "", errors.New("provider down")
		}
		return "We cannot refund after 30 days.", nil
	})
	rep, err := eval.Evaluate(ctx, target, eval.Cases{{Input: "refund 45 days", Expect: eval.Rubric("declines; cites 30-day policy")}},
		eval.Judge(judge), eval.Repeat(3), eval.Threshold(0.45))
	if err != nil {
		t.Fatal(err)
	}
	c := rep.Cases[0]
	if len(c.Attempts) != 3 || c.Attempts[2].Error != "provider down" || c.Attempts[1].Reason != "vague" {
		t.Fatalf("attempts = %+v", c.Attempts)
	}
	if c.Score < 0.466 || c.Score > 0.467 || !c.Pass {
		t.Errorf("score = %v pass = %v, want the mean 1.4/3 over the threshold", c.Score, c.Pass)
	}
	reqs := judge.Requests()
	if len(reqs) != 2 || reqs[0].Output == nil || !strings.Contains(reqs[0].Messages[0].Text(), "cites 30-day policy") || !strings.Contains(reqs[0].Messages[0].Text(), "We cannot refund") {
		t.Errorf("judge requests = %+v", reqs)
	}

	if _, err := eval.Evaluate(ctx, target, eval.Cases{{Input: "x", Expect: eval.Rubric("y")}}); !errors.Is(err, eval.ErrNoJudge) {
		t.Errorf("no judge: %v", err)
	}
	if _, err := eval.Evaluate(ctx, target, eval.Cases{{Input: "x"}}); err == nil {
		t.Error("case without Expect accepted")
	}
}

func TestModelTarget(t *testing.T) {
	m := aitest.NewModel(aitest.Text("Paris"))
	rep, err := eval.Evaluate(ctx, eval.Model(m, ai.WithSystem("Be brief.")), eval.Cases{{Input: "Capital of France?", Expect: eval.Contains("paris")}}, eval.Threshold(1))
	if err != nil || !rep.Passed() {
		t.Fatalf("%v %+v", err, rep)
	}
}

func TestRunWritesReport(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(eval.ReportDirEnv, dir)
	rep := eval.Run(t, echo(""), eval.Cases{{Name: "greets", Input: "hello", Expect: eval.Contains("hello")}})
	if !rep.Passed() || rep.Test != t.Name() || rep.Dir == "" {
		t.Fatalf("report = %+v", rep)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	if len(files) != 1 || !strings.HasPrefix(filepath.Base(files[0]), "TestRunWritesReport-") {
		t.Fatalf("files = %v", files)
	}
	b, _ := os.ReadFile(files[0])
	var got eval.Report
	if err := json.Unmarshal(b, &got); err != nil || got.Cases[0].Name != "greets" || got.Cases[0].Attempts[0].Value != 1 {
		t.Errorf("written = %s (%v)", b, err)
	}
}
