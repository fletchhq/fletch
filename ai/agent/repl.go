package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"iter"
	"strings"

	"github.com/fletchhq/fletch/ai"
	"github.com/fletchhq/fletch/cli"
)

// Commands returns the app commands for agents: `ai chat [agent]`, a
// terminal chat that streams answers, shows tool calls, asks y/n/e at each
// approval, and continues a thread with --thread. Add them to the app's
// command runner.
func Commands(agents ...*Agent) []cli.Command {
	return []cli.Command{{
		Name:    "ai",
		Summary: "Chat with an AI agent in the terminal",
		Usage:   "ai chat [agent] [--thread id]",
		Flags: func(fs *flag.FlagSet) {
			fs.String("thread", "", "continue this thread")
		},
		Run: func(ctx context.Context, c *cli.Context) error {
			if c.NArg() == 0 || c.Arg(0) != "chat" || c.NArg() > 2 {
				return fmt.Errorf("%w: ai chat [agent] [--thread id]", cli.ErrUsage)
			}
			a, err := pick(agents, c.Arg(1))
			if err != nil {
				return err
			}
			r := &repl{a: a, in: bufio.NewScanner(c.Stdin), out: c.Stdout, thread: c.String("thread")}
			return r.run(ctx)
		},
	}}
}

func pick(agents []*Agent, name string) (*Agent, error) {
	var names []string
	for _, a := range agents {
		if a.name == name || (name == "" && len(agents) == 1) {
			return a, nil
		}
		names = append(names, a.name)
	}
	if name == "" {
		return nil, fmt.Errorf("%w: name an agent: %s", cli.ErrUsage, strings.Join(names, ", "))
	}
	return nil, fmt.Errorf("%w: no agent named %q (have %s)", cli.ErrUsage, name, strings.Join(names, ", "))
}

type repl struct {
	a      *Agent
	in     *bufio.Scanner
	out    io.Writer
	thread string
}

func (r *repl) printf(format string, args ...any) { fmt.Fprintf(r.out, format, args...) }

func (r *repl) line(prompt string) (string, bool) {
	r.printf("%s", prompt)
	if !r.in.Scan() {
		return "", false
	}
	return strings.TrimSpace(r.in.Text()), true
}

func (r *repl) run(ctx context.Context) error {
	if r.a.store != nil {
		if r.thread == "" {
			r.thread = newID("th_")
		}
		r.printf("%s · thread %s (continue with --thread %s) · /exit to quit\n", r.a.name, r.thread, r.thread)
	} else {
		r.printf("%s · no thread store, each message stands alone · /exit to quit\n", r.a.name)
	}
	for {
		text, ok := r.line("> ")
		if !ok || text == "/exit" {
			return r.in.Err()
		}
		if text == "" {
			continue
		}
		if err := r.turn(ctx, ai.User(text)); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.printf("error: %v\n", err)
		}
	}
}

func (r *repl) turn(ctx context.Context, in ai.Message) error {
	if r.a.store == nil {
		_, err := r.render(r.a.Stream(ctx, "", in))
		return err
	}
	id, err := r.a.Begin(ctx, r.thread, in)
	if err != nil {
		return err
	}
	for {
		pending, err := r.render(r.a.ResumeStream(ctx, id))
		if err != nil || len(pending) == 0 {
			return err
		}
		for _, req := range pending {
			d, ok := r.decide(req)
			if !ok {
				return errors.New("input ended before a decision")
			}
			if _, err := r.a.Resolve(ctx, ApprovalID(id, req.ID), d); err != nil {
				return err
			}
		}
	}
}

// render prints a stream and returns the calls that wait for approval.
func (r *repl) render(seq iter.Seq2[ai.Event, error]) ([]ai.ApprovalRequest, error) {
	var pending []ai.ApprovalRequest
	midLine := false
	newline := func() {
		if midLine {
			r.printf("\n")
			midLine = false
		}
	}
	for e, err := range seq {
		if err != nil {
			newline()
			return nil, err
		}
		switch x := e.(type) {
		case ai.TextDelta:
			r.printf("%s", x.Text)
			midLine = !strings.HasSuffix(x.Text, "\n")
		case ai.ToolCallEnd:
			newline()
			r.printf("→ %s(%s)\n", x.Call.Name, x.Call.Args)
		case ai.ToolResult:
			newline()
			mark := "←"
			if x.IsError {
				mark = "✗"
			}
			r.printf("%s %s: %s\n", mark, x.Name, clip(string(x.Output), 200))
		case ai.ApprovalRequested:
			pending = append(pending, x.Request)
		}
	}
	newline()
	return pending, nil
}

func (r *repl) decide(req ai.ApprovalRequest) (Decision, bool) {
	for {
		answer, ok := r.line(fmt.Sprintf("Allow %s(%s)? [y]es [n]o [e]dit: ", req.Tool, req.Args))
		if !ok {
			return Decision{}, false
		}
		switch strings.ToLower(answer) {
		case "y", "yes":
			return Approve(), true
		case "n", "no":
			reason, ok := r.line("Reason for the model: ")
			return Reject(reason), ok
		case "e", "edit":
			for {
				args, ok := r.line("New arguments (JSON, empty to go back): ")
				if !ok {
					return Decision{}, false
				}
				if args == "" {
					break
				}
				if json.Valid([]byte(args)) {
					return Edit(json.RawMessage(args)), true
				}
				r.printf("not valid JSON\n")
			}
		}
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
