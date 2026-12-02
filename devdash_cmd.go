package fletch

import (
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/fletchhq/fletch/cli"
)

// dashCommand is one command in the commands panel.
type dashCommand struct {
	cli.CommandSpec
	Runnable bool   `json:"runnable"`
	Reason   string `json:"reason,omitempty"`
}

// daemonCommands run until stopped, so the dashboard does not start them.
var daemonCommands = []string{"serve", "work"}

func (d *dashboard) commands(*http.Request) (any, error) {
	cmds := d.app.Commands()
	out := make([]dashCommand, 0, len(cmds))
	for _, c := range cmds {
		dc := dashCommand{CommandSpec: cli.Spec(c), Runnable: true}
		if slices.Contains(daemonCommands, c.Name) {
			dc.Runnable, dc.Reason = false, "long-running daemon"
		}
		out = append(out, dc)
	}
	return out, nil
}

type runCommandRequest struct {
	Command string         `json:"command"`
	Args    []string       `json:"args"`
	Flags   map[string]any `json:"flags"`
}

// commandArgs is the command line of req: the command, its flags as
// --name=value in name order, then its arguments. Flags the command does not
// declare are an error.
func commandArgs(spec cli.CommandSpec, req runCommandRequest) ([]string, error) {
	args := []string{req.Command}
	names := make([]string, 0, len(req.Flags))
	for name := range req.Flags {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if !slices.ContainsFunc(spec.Flags, func(f cli.FlagSpec) bool { return f.Name == name }) {
			return nil, fmt.Errorf("%s has no flag --%s", req.Command, name)
		}
		v := req.Flags[name]
		if v == nil {
			continue
		}
		args = append(args, "--"+name+"="+fmt.Sprint(v))
	}
	if len(req.Args) > 0 {
		args = append(args, "--")
		args = append(args, req.Args...)
	}
	return args, nil
}

// runCommand runs one of the app's commands in this process and streams its
// output as server-sent events: stdout and stderr with {"text": ...}, then
// done with the exit code. Closing the stream cancels the command's
// context.
func (d *dashboard) runCommand(w http.ResponseWriter, r *http.Request) {
	var req runCommandRequest
	if !readDashJSON(w, r, &req) {
		return
	}
	if slices.Contains(daemonCommands, req.Command) {
		dashError(w, http.StatusBadRequest, req.Command+" is a long-running daemon; run it from a terminal")
		return
	}
	var spec cli.CommandSpec
	found := false
	for _, c := range d.app.Commands() {
		if c.Name == req.Command {
			spec, found = cli.Spec(c), true
		}
	}
	if !found {
		dashError(w, http.StatusBadRequest, fmt.Sprintf("no command %q", req.Command))
		return
	}
	args, err := commandArgs(spec, req)
	if err != nil {
		dashError(w, http.StatusBadRequest, err.Error())
		return
	}

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	sse := &sseStream{w: w, rc: rc}
	sse.send("start", map[string]any{"command": req.Command, "argv": args})
	start := time.Now()
	stdout, stderr := sse.writer("stdout"), sse.writer("stderr")
	code := d.app.runner(strings.NewReader(""), stdout, stderr).Main(d.app.commandContext(r.Context()), args)
	sse.send("done", map[string]any{"exit_code": code, "duration_ms": float64(time.Since(start).Microseconds()) / 1000})
}

// sseStream writes server-sent events from several goroutines.
type sseStream struct {
	mu sync.Mutex
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (s *sseStream) send(event string, v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeSSE(s.w, event, v)
	s.rc.Flush()
}

func (s *sseStream) writer(event string) sseWriter { return sseWriter{s, event} }

// sseWriter sends each Write as one event with {"text": ...}.
type sseWriter struct {
	s     *sseStream
	event string
}

func (w sseWriter) Write(p []byte) (int, error) {
	w.s.send(w.event, map[string]string{"text": string(p)})
	return len(p), nil
}
