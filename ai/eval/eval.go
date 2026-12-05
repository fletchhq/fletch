// Package eval grades an AI target against cases with deterministic checks
// or a judge model. Evals spend tokens, so they live in tests behind the
// eval build tag and run with `fletch test --evals`:
//
//	//go:build eval
//
//	func TestRefunds(t *testing.T) {
//		eval.Run(t, eval.Model(assistant), eval.Cases{
//			{Input: "I want a refund for a 45-day-old order", Expect: eval.Rubric("declines; cites the 30-day policy")},
//		}, eval.Judge(judge), eval.Threshold(0.8), eval.Repeat(3))
//	}
//
// When ReportDirEnv names a directory, Run writes one JSON Report there per
// call; `fletch test --evals` collects them into .fletch/evals.
package eval

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fletchhq/fletch/ai"
)

// ReportDirEnv names the environment variable that holds the directory Run
// writes its reports to.
const ReportDirEnv = "FLETCH_EVAL_REPORT_DIR"

// DefaultThreshold is the mean score a case needs when Threshold is not set.
const DefaultThreshold = 0.8

// Target is what an eval asks: an agent, a model, or any function from
// input to answer.
type Target interface {
	Answer(ctx context.Context, input string) (string, error)
}

// Func adapts a function to a Target.
type Func func(ctx context.Context, input string) (string, error)

// Answer calls f.
func (f Func) Answer(ctx context.Context, input string) (string, error) { return f(ctx, input) }

// Model returns a Target that sends the input to m as a user message.
func Model(m ai.Model, opts ...ai.Option) Target {
	return Func(func(ctx context.Context, input string) (string, error) {
		res, err := ai.GenerateText(ctx, m, ai.User(input), opts...)
		if err != nil {
			return "", err
		}
		return res.Text(), nil
	})
}

// Score is a grade from 0 (fails) to 1 (meets the expectation fully).
type Score struct {
	Value  float64 `json:"score"`
	Reason string  `json:"reason,omitempty"`
}

// Expectation grades one answer. judge is the Judge model, or nil.
type Expectation interface {
	Grade(ctx context.Context, judge ai.Model, input, output string) (Score, error)
}

// Case is one input and what its answer must meet.
type Case struct {
	// Name names the case in reports; default "case_<n>".
	Name   string
	Input  string
	Expect Expectation
}

// Cases is a list of Case.
type Cases []Case

// ErrNoJudge is returned for a Rubric case when no Judge is set.
var ErrNoJudge = errors.New("eval: a Rubric needs eval.Judge(model)")

type rubric string

// Rubric is graded by the Judge model against criteria written in plain
// language.
func Rubric(criteria string) Expectation { return rubric(criteria) }

const judgeSystem = `You grade an AI assistant's answer against a rubric. Score from 0 to 1: 1 when the answer meets every criterion, 0 when it meets none, partial credit in between. Judge only what the rubric asks. Give a one-sentence reason.`

type verdict struct {
	Score  float64 `json:"score" desc:"0 to 1" validate:"min=0,max=1"`
	Reason string  `json:"reason" desc:"One sentence"`
}

func (r rubric) Grade(ctx context.Context, judge ai.Model, input, output string) (Score, error) {
	if judge == nil {
		return Score{}, ErrNoJudge
	}
	prompt := "Rubric:\n" + string(r) + "\n\nUser input:\n" + input + "\n\nAssistant answer:\n" + output
	v, _, err := ai.GenerateObject[verdict](ctx, judge, ai.User(prompt), ai.WithSystem(judgeSystem))
	if err != nil {
		return Score{}, fmt.Errorf("eval: judge: %w", err)
	}
	return Score{Value: min(max(v.Score, 0), 1), Reason: v.Reason}, nil
}

type contains []string

// Contains scores the share of subs that the answer contains, ignoring
// case.
func Contains(subs ...string) Expectation { return contains(subs) }

func (c contains) Grade(_ context.Context, _ ai.Model, _, output string) (Score, error) {
	if len(c) == 0 {
		return Score{Value: 1}, nil
	}
	low := strings.ToLower(output)
	var missing []string
	for _, s := range c {
		if !strings.Contains(low, strings.ToLower(s)) {
			missing = append(missing, s)
		}
	}
	sc := Score{Value: float64(len(c)-len(missing)) / float64(len(c))}
	if len(missing) > 0 {
		sc.Reason = fmt.Sprintf("missing %q", missing)
	}
	return sc, nil
}

// CheckFunc is an Expectation written as a function of the answer.
type CheckFunc func(output string) Score

// Grade calls f.
func (f CheckFunc) Grade(_ context.Context, _ ai.Model, _, output string) (Score, error) {
	return f(output), nil
}

// Option configures Evaluate and Run.
type Option func(*config)

type config struct {
	judge     ai.Model
	threshold float64
	repeat    int
}

// Judge sets the model that grades Rubric cases.
func Judge(m ai.Model) Option { return func(c *config) { c.judge = m } }

// Threshold sets the mean score a case needs to pass. Default
// DefaultThreshold.
func Threshold(v float64) Option { return func(c *config) { c.threshold = v } }

// Repeat asks each case n times and averages the scores, since answers
// vary between runs. Default 1.
func Repeat(n int) Option { return func(c *config) { c.repeat = max(n, 1) } }

// Attempt is one answer to a case and its grade.
type Attempt struct {
	Output string `json:"output"`
	Score
	Error string `json:"error,omitempty"`
}

// CaseResult is how one case did.
type CaseResult struct {
	Name      string    `json:"name"`
	Input     string    `json:"input"`
	Score     float64   `json:"score"`
	Threshold float64   `json:"threshold"`
	Pass      bool      `json:"pass"`
	Attempts  []Attempt `json:"attempts"`
}

// Report is the result of one Evaluate or Run.
type Report struct {
	// Test is the test's name and Dir the package directory; Run sets them.
	Test  string       `json:"test,omitempty"`
	Dir   string       `json:"dir,omitempty"`
	Cases []CaseResult `json:"cases"`
}

// Passed reports whether every case passed.
func (r *Report) Passed() bool {
	for _, c := range r.Cases {
		if !c.Pass {
			return false
		}
	}
	return true
}

// Evaluate asks target each case and grades the answers. An answer that
// fails, or a grade that errors, scores 0 for that attempt. Only an
// expectation that cannot be graded at all, such as a Rubric with no
// Judge, returns an error.
func Evaluate(ctx context.Context, target Target, cases Cases, opts ...Option) (*Report, error) {
	cfg := config{threshold: DefaultThreshold, repeat: 1}
	for _, o := range opts {
		o(&cfg)
	}
	if target == nil {
		return nil, errors.New("eval: nil target")
	}
	rep := &Report{Cases: make([]CaseResult, 0, len(cases))}
	for i, c := range cases {
		if c.Expect == nil {
			return nil, fmt.Errorf("eval: case %d has no Expect", i+1)
		}
		if _, ok := c.Expect.(rubric); ok && cfg.judge == nil {
			return nil, ErrNoJudge
		}
		cr := CaseResult{Name: c.Name, Input: c.Input, Threshold: cfg.threshold}
		if cr.Name == "" {
			cr.Name = fmt.Sprintf("case_%d", i+1)
		}
		var sum float64
		for range cfg.repeat {
			a := Attempt{}
			out, err := target.Answer(ctx, c.Input)
			if err != nil {
				a.Error = err.Error()
			} else {
				a.Output = out
				sc, err := c.Expect.Grade(ctx, cfg.judge, c.Input, out)
				if err != nil {
					a.Error = err.Error()
				} else {
					a.Score = sc
				}
			}
			sum += a.Value
			cr.Attempts = append(cr.Attempts, a)
		}
		cr.Score = sum / float64(cfg.repeat)
		cr.Pass = cr.Score >= cfg.threshold
		rep.Cases = append(rep.Cases, cr)
	}
	return rep, nil
}

// Run is Evaluate as a test: each case is a subtest that fails below the
// threshold. With ReportDirEnv set it also writes the report there.
func Run(t *testing.T, target Target, cases Cases, opts ...Option) *Report {
	t.Helper()
	rep, err := Evaluate(t.Context(), target, cases, opts...)
	if err != nil {
		t.Fatal(err)
	}
	rep.Test = t.Name()
	if wd, err := os.Getwd(); err == nil {
		rep.Dir = wd
	}
	for _, c := range rep.Cases {
		t.Run(c.Name, func(t *testing.T) {
			if !c.Pass {
				var why []string
				for _, a := range c.Attempts {
					why = append(why, attemptReason(a))
				}
				t.Errorf("score %.2f < threshold %.2f: %s", c.Score, c.Threshold, strings.Join(why, "; "))
			}
		})
	}
	if dir := os.Getenv(ReportDirEnv); dir != "" {
		if err := writeReport(dir, rep); err != nil {
			t.Errorf("eval: write report: %v", err)
		}
	}
	return rep
}

func attemptReason(a Attempt) string {
	if a.Error != "" {
		return "error: " + a.Error
	}
	if a.Reason != "" {
		return a.Reason
	}
	return fmt.Sprintf("%.2f", a.Value)
}

func writeReport(dir string, rep *Report) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	name := strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ' ' || r == ':' {
			return '_'
		}
		return r
	}, rep.Test) + "-" + hex.EncodeToString(suffix) + ".json"
	return os.WriteFile(filepath.Join(dir, name), b, 0o644)
}
