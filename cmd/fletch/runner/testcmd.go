package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const testUsage = `usage:
  fletch test [--evals] [--baseline <file>] [--tolerance 0.05] [--json] [packages and go test flags...]`

// evalReportDirEnv is ai/eval's ReportDirEnv: eval.Run writes one report
// per call into the directory it names. The CLI does not link ai/eval.
const evalReportDirEnv = "FLETCH_EVAL_REPORT_DIR"

// evalsDir holds one JSON file per fletch test --evals run.
const evalsDir = ".fletch/evals"

// evalReport is the JSON report of one eval.Run.
type evalReport struct {
	Test  string `json:"test"`
	Dir   string `json:"dir"`
	Cases []struct {
		Name      string  `json:"name"`
		Score     float64 `json:"score"`
		Threshold float64 `json:"threshold"`
		Pass      bool    `json:"pass"`
	} `json:"cases"`
}

// evalCase is one case of a run, keyed by package directory, test, and
// case name.
type evalCase struct {
	Key       string  `json:"key"`
	Score     float64 `json:"score"`
	Threshold float64 `json:"threshold"`
	Pass      bool    `json:"pass"`
}

// evalRun is a file in .fletch/evals.
type evalRun struct {
	CreatedAt    time.Time         `json:"created_at"`
	GoTestPassed bool              `json:"go_test_passed"`
	Cases        []evalCase        `json:"cases"`
	Reports      []json.RawMessage `json:"reports"`
}

// evalDiff compares a run with its baseline.
type evalDiff struct {
	Baseline     string     `json:"baseline,omitempty"`
	Failed       []evalCase `json:"failed,omitempty"`
	Regressed    []evalMove `json:"regressed,omitempty"`
	Improved     []evalMove `json:"improved,omitempty"`
	Added        []string   `json:"added,omitempty"`
	Removed      []string   `json:"removed,omitempty"`
	GoTestFailed bool       `json:"go_test_failed,omitempty"`
}

type evalMove struct {
	Key  string  `json:"key"`
	From float64 `json:"from"`
	To   float64 `json:"to"`
}

func (d evalDiff) ok() bool { return !d.GoTestFailed && len(d.Failed) == 0 && len(d.Regressed) == 0 }

// diffEvals reports cur's failures and how it moved from prev: a case
// regresses when it passed and now fails, or when its score fell by more
// than tol.
func diffEvals(prev *evalRun, cur evalRun, tol float64) evalDiff {
	d := evalDiff{GoTestFailed: !cur.GoTestPassed}
	before := map[string]evalCase{}
	if prev != nil {
		for _, c := range prev.Cases {
			before[c.Key] = c
		}
	}
	seen := map[string]bool{}
	for _, c := range cur.Cases {
		seen[c.Key] = true
		if !c.Pass {
			d.Failed = append(d.Failed, c)
		}
		p, ok := before[c.Key]
		switch {
		case prev == nil:
		case !ok:
			d.Added = append(d.Added, c.Key)
		case p.Pass && !c.Pass, c.Score < p.Score-tol:
			d.Regressed = append(d.Regressed, evalMove{c.Key, p.Score, c.Score})
		case !p.Pass && c.Pass, c.Score > p.Score+tol:
			d.Improved = append(d.Improved, evalMove{c.Key, p.Score, c.Score})
		}
	}
	if prev != nil {
		for _, c := range prev.Cases {
			if !seen[c.Key] {
				d.Removed = append(d.Removed, c.Key)
			}
		}
	}
	return d
}

// latestEvalRun returns the newest run in dir, by file name.
func latestEvalRun(dir string) (string, *evalRun, error) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		return "", nil, err
	}
	slices.Sort(files)
	return readEvalRun(files[len(files)-1])
}

func readEvalRun(path string) (string, *evalRun, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", nil, err
	}
	var run evalRun
	if err := json.Unmarshal(b, &run); err != nil {
		return "", nil, fmt.Errorf("%s: %w", path, err)
	}
	return path, &run, nil
}

// collectEvalReports reads the reports eval.Run wrote into dir, with case
// keys relative to root.
func collectEvalReports(dir, root string) (evalRun, error) {
	var run evalRun
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".json") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		var r evalReport
		if err := json.Unmarshal(b, &r); err != nil {
			return fmt.Errorf("eval report %s: %w", filepath.Base(p), err)
		}
		pkg := r.Dir
		if rel, err := filepath.Rel(root, r.Dir); err == nil && !strings.HasPrefix(rel, "..") {
			pkg = filepath.ToSlash(rel)
		}
		for _, c := range r.Cases {
			run.Cases = append(run.Cases, evalCase{Key: pkg + ":" + r.Test + "/" + c.Name, Score: c.Score, Threshold: c.Threshold, Pass: c.Pass})
		}
		run.Reports = append(run.Reports, json.RawMessage(b))
		return nil
	})
	slices.SortFunc(run.Cases, func(a, b evalCase) int { return cmp.Compare(a.Key, b.Key) })
	return run, err
}

// testCmd runs go test; with --evals it runs the eval-tagged tests, keeps
// the result in .fletch/evals, and fails on a failing or regressed case.
func testCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	o, goFwd, err := parseTestArgs(args)
	if err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(stderr, "fletch test:", err)
		}
		fmt.Fprintln(stderr, testUsage)
		return 2
	}
	evals, baseline, tol, asJSON := &o.evals, &o.baseline, &o.tolerance, &o.json
	goArgs := []string{"test"}
	if *evals {
		goArgs = append(goArgs, "-tags", "eval", "-count=1")
	}
	goArgs = append(goArgs, goFwd...)
	if !hasTestPackage(goFwd) {
		goArgs = append(goArgs, "./...")
	}
	goOut := stdout
	if *asJSON {
		goOut = stderr
	}
	cmd := exec.CommandContext(ctx, "go", goArgs...)
	cmd.Stdout, cmd.Stderr, cmd.Stdin = goOut, stderr, os.Stdin
	if !*evals {
		var exitErr *exec.ExitError
		if err := cmd.Run(); errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		} else if err != nil {
			fmt.Fprintln(stderr, "fletch test:", err)
			return 1
		}
		return 0
	}
	tmp, err := os.MkdirTemp("", "fletch-evals-")
	if err != nil {
		fmt.Fprintln(stderr, "fletch test:", err)
		return 1
	}
	defer os.RemoveAll(tmp)
	cmd.Env = append(os.Environ(), evalReportDirEnv+"="+tmp)
	runErr := cmd.Run()
	var exitErr *exec.ExitError
	if runErr != nil && !errors.As(runErr, &exitErr) {
		fmt.Fprintln(stderr, "fletch test:", runErr)
		return 1
	}
	root, _ := os.Getwd()
	cur, err := collectEvalReports(tmp, root)
	if err != nil {
		fmt.Fprintln(stderr, "fletch test:", err)
		return 1
	}
	cur.CreatedAt, cur.GoTestPassed = time.Now().UTC(), runErr == nil
	if len(cur.Cases) == 0 {
		fmt.Fprintln(stderr, "fletch test: no evals ran; write tests behind //go:build eval that call eval.Run")
		if runErr != nil {
			return 1
		}
		return 0
	}
	var prevPath string
	var prev *evalRun
	if *baseline != "" {
		prevPath, prev, err = readEvalRun(*baseline)
	} else {
		prevPath, prev, err = latestEvalRun(evalsDir)
	}
	if err != nil {
		fmt.Fprintln(stderr, "fletch test: baseline:", err)
		return 1
	}
	diff := diffEvals(prev, cur, *tol)
	diff.Baseline = filepath.ToSlash(prevPath)
	saved, err := saveEvalRun(cur)
	if err != nil {
		fmt.Fprintln(stderr, "fletch test:", err)
		return 1
	}
	if *asJSON {
		writeValue(stdout, stderr, map[string]any{"run": saved, "cases": cur.Cases, "diff": diff, "ok": diff.ok()})
	} else {
		printEvalDiff(stdout, saved, cur, diff)
	}
	if !diff.ok() {
		return 1
	}
	return 0
}

func saveEvalRun(run evalRun) (string, error) {
	if err := os.MkdirAll(evalsDir, 0o755); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return "", err
	}
	stamp := run.CreatedAt.Format("20060102T150405Z")
	for i := 0; ; i++ {
		name := stamp + ".json"
		if i > 0 {
			name = fmt.Sprintf("%s-%d.json", stamp, i)
		}
		p := filepath.Join(evalsDir, name)
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, werr := f.Write(append(b, '\n'))
		if cerr := f.Close(); werr == nil {
			werr = cerr
		}
		return filepath.ToSlash(p), werr
	}
}

func printEvalDiff(w io.Writer, saved string, cur evalRun, d evalDiff) {
	passed := 0
	for _, c := range cur.Cases {
		if c.Pass {
			passed++
		}
	}
	fmt.Fprintf(w, "evals: %d/%d cases passed; saved %s\n", passed, len(cur.Cases), saved)
	if d.Baseline == "" {
		fmt.Fprintln(w, "baseline: none (this run is the first)")
	} else {
		fmt.Fprintf(w, "baseline: %s\n", d.Baseline)
	}
	for _, c := range d.Failed {
		fmt.Fprintf(w, "  FAIL      %s  %.2f < %.2f\n", c.Key, c.Score, c.Threshold)
	}
	for _, m := range d.Regressed {
		fmt.Fprintf(w, "  REGRESSED %s  %.2f -> %.2f\n", m.Key, m.From, m.To)
	}
	for _, m := range d.Improved {
		fmt.Fprintf(w, "  improved  %s  %.2f -> %.2f\n", m.Key, m.From, m.To)
	}
	for _, k := range d.Added {
		fmt.Fprintf(w, "  new       %s\n", k)
	}
	for _, k := range d.Removed {
		fmt.Fprintf(w, "  removed   %s\n", k)
	}
	if d.GoTestFailed {
		fmt.Fprintln(w, "go test failed")
	}
}

type testOpts struct {
	evals     bool
	baseline  string
	tolerance float64
	json      bool
}

// parseTestArgs takes fletch test's own flags and returns everything else,
// in order, for go test. Scanning for own flags stops at "--".
func parseTestArgs(args []string) (testOpts, []string, error) {
	o := testOpts{tolerance: 0.05}
	var fwd []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			fwd = append(fwd, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			fwd = append(fwd, a)
			continue
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		switch name {
		case "h", "help":
			return o, nil, flag.ErrHelp
		case "evals", "json":
			b := true
			if hasVal {
				var err error
				if b, err = strconv.ParseBool(val); err != nil {
					return o, nil, fmt.Errorf("invalid value %q for -%s", val, name)
				}
			}
			if name == "evals" {
				o.evals = b
			} else {
				o.json = b
			}
		case "baseline", "tolerance":
			if !hasVal {
				if i+1 >= len(args) {
					return o, nil, fmt.Errorf("flag needs an argument: -%s", name)
				}
				i++
				val = args[i]
			}
			if name == "baseline" {
				o.baseline = val
				break
			}
			f, err := strconv.ParseFloat(val, 64)
			if err != nil {
				return o, nil, fmt.Errorf("invalid value %q for -tolerance", val)
			}
			o.tolerance = f
		default:
			fwd = append(fwd, a)
		}
	}
	return o, fwd, nil
}

var goTestValueFlags = []string{"run", "bench", "count", "cpu", "timeout", "tags", "parallel", "skip", "shuffle", "coverprofile", "covermode", "coverpkg", "benchtime", "list", "fuzz", "fuzztime", "o", "p", "mod", "vet", "ldflags", "gcflags", "exec", "outputdir", "blockprofile", "cpuprofile", "memprofile", "mutexprofile", "trace"}

// hasTestPackage reports whether args name a package, skipping the values
// of go test flags written as "-run X".
func hasTestPackage(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			return true
		}
		if !strings.Contains(a, "=") && slices.Contains(goTestValueFlags, strings.TrimLeft(a, "-")) {
			i++
		}
	}
	return false
}
