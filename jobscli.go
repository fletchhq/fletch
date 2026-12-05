package fletch

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
	"github.com/fletchhq/fletch/quiver"
)

func jobsUsageError(format string, args ...any) error {
	return &cli.ExitError{Code: 2, Err: fmt.Errorf("jobs: "+format, args...)}
}

// jobsManager is the app's queue as a Manager, or an error that says why
// another process could not manage it.
func (a *App) cliJobsManager() (quiver.Manager, error) {
	if d := a.queue.Describe(); d.Provider == "quiver.memory" {
		return nil, &ax.ToolError{Code: "queue_in_process", Message: "jobs: the job queue is in process (quiver.memory), so another process sees no jobs", Hint: "give the app a shared queue with fletch.WithDB or fletch.WithQuiver"}
	}
	m, ok := a.queue.(quiver.Manager)
	if !ok {
		return nil, fmt.Errorf("jobs: the job queue %s cannot be managed", a.queue.Describe().Provider)
	}
	return m, nil
}

func (a *App) jobsCommand() cli.Command {
	return cli.Command{
		Name: "jobs", BuiltIn: true,
		Usage:   "jobs list|stats|retry <id>|cancel <id>|pause <queue>|resume <queue> [--queue q] [--state s] [--limit n] [--json]",
		Summary: "List, inspect, retry, cancel, pause, and resume the job queue's jobs",
		Flags: func(fs *flag.FlagSet) {
			fs.String("queue", "", "list: only jobs of this queue")
			fs.String("state", "", "list: only jobs in this state (pending, running, completed, failed, cancelled)")
			fs.Int("limit", 50, "list: at most this many jobs, newest first")
			fs.Bool("json", false, "print JSON")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			err := a.runJobs(ctx, c)
			if err == nil || !c.Bool("json") {
				return err
			}
			code := cli.ExitCode(err)
			_ = jobsJSON(c, map[string]*ax.ToolError{"error": jobsToolError(err, code)})
			return cli.Exit(code)
		},
	}
}

// jobsToolError is err as the {"error":{...}} of jobs --json.
func jobsToolError(err error, exitCode int) *ax.ToolError {
	if te, ok := errors.AsType[*ax.ToolError](err); ok {
		return te
	}
	code := "jobs_failed"
	if exitCode == 2 {
		code = "bad_arguments"
	}
	return &ax.ToolError{Code: code, Message: err.Error()}
}

func (a *App) runJobs(ctx context.Context, c *cli.Context) error {
	if c.NArg() == 0 {
		return jobsUsageError("name one of list, stats, retry <id>, cancel <id>, pause <queue>, resume <queue>")
	}
	action, rest := c.Arg(0), c.Args[1:]
	needsArg := action == "retry" || action == "cancel" || action == "pause" || action == "resume"
	switch {
	case action != "list" && action != "stats" && !needsArg:
		return jobsUsageError("unknown action %q (list, stats, retry, cancel, pause, resume)", action)
	case needsArg && len(rest) != 1:
		what := "a job id"
		if action == "pause" || action == "resume" {
			what = "a queue name"
		}
		return jobsUsageError("%s needs %s", action, what)
	case !needsArg && len(rest) != 0:
		return jobsUsageError("%s takes no arguments", action)
	}
	m, err := a.cliJobsManager()
	if err != nil {
		return err
	}
	switch action {
	case "list":
		return jobsList(ctx, c, m)
	case "stats":
		return jobsStats(ctx, c, m)
	}
	var done string
	switch action {
	case "retry":
		err, done = m.Retry(ctx, rest[0]), "retried"
	case "cancel":
		err, done = m.Cancel(ctx, rest[0]), "cancelled"
	case "pause":
		err, done = m.PauseQueue(ctx, rest[0]), "paused"
	case "resume":
		err, done = m.ResumeQueue(ctx, rest[0]), "resumed"
	}
	if errors.Is(err, quiver.ErrJobNotFound) {
		return &cli.ExitError{Code: 1, Err: &ax.ToolError{Code: "not_found", Message: fmt.Sprintf("jobs %s: no job %s", action, rest[0]), Hint: "list the jobs with fletch jobs list"}}
	}
	if err != nil {
		return fmt.Errorf("jobs %s: %w", action, err)
	}
	if c.Bool("json") {
		return jobsJSON(c, map[string]any{"ok": true, "action": action, "target": rest[0]})
	}
	fmt.Fprintln(c.Stdout, cli.StyleFor(c.Stdout).Green(done), rest[0])
	return nil
}

func jobsJSON(c *cli.Context, v any) error {
	enc := json.NewEncoder(c.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func jobsList(ctx context.Context, c *cli.Context, m quiver.Manager) error {
	state := quiver.JobState(c.String("state"))
	if state != "" && !validJobState(state) {
		return jobsUsageError("unknown --state %q", state)
	}
	jobs, err := m.Jobs(ctx, quiver.JobFilter{State: state, Queue: c.String("queue"), Limit: c.Int("limit")})
	if err != nil {
		return fmt.Errorf("jobs list: %w", err)
	}
	if jobs == nil {
		jobs = []*quiver.RawJob{}
	}
	if c.Bool("json") {
		return jobsJSON(c, jobs)
	}
	st := cli.StyleFor(c.Stdout)
	rows := make([][]string, len(jobs))
	for i, j := range jobs {
		rows[i] = []string{j.ID, string(j.State), j.Queue, j.Kind, strconv.Itoa(j.Attempt) + "/" + strconv.Itoa(j.MaxAttempts), jobTime(j.EnqueuedAt), st.Dim(oneLine(j.Error, 60))}
	}
	cli.Table(c.Stdout, st, "", []string{"ID", "STATE", "QUEUE", "KIND", "TRIES", "ENQUEUED", "ERROR"}, rows)
	return nil
}

func jobsStats(ctx context.Context, c *cli.Context, m quiver.Manager) error {
	stats, err := m.QueueStats(ctx)
	if err != nil {
		return fmt.Errorf("jobs stats: %w", err)
	}
	if stats == nil {
		stats = []quiver.QueueStats{}
	}
	if c.Bool("json") {
		return jobsJSON(c, stats)
	}
	st := cli.StyleFor(c.Stdout)
	head := []string{"QUEUE", "PAUSED"}
	for _, s := range quiver.JobStates {
		head = append(head, strings.ToUpper(string(s)))
	}
	rows := make([][]string, len(stats))
	for i, q := range stats {
		paused := st.Dim("no")
		if q.Paused {
			paused = st.Yellow("yes")
		}
		row := []string{q.Name, paused}
		for _, s := range quiver.JobStates {
			row = append(row, strconv.Itoa(q.Counts[s]))
		}
		rows[i] = row
	}
	cli.Table(c.Stdout, st, "", head, rows)
	return nil
}

func validJobState(s quiver.JobState) bool {
	for _, v := range quiver.JobStates {
		if v == s {
			return true
		}
	}
	return false
}

func jobTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n-1] + "…"
	}
	return s
}
