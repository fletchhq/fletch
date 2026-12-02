// Package cli is a small command runner over the standard library's flag
// package: named commands with their own flags, help, and a JSON manifest
// of every command for tools that drive a program from outside.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ManifestFlag asks a Runner for its Manifest as JSON instead of running a
// command: `prog --fletch-commands --json`.
const ManifestFlag = "--fletch-commands"

// Command is one subcommand.
type Command struct {
	// Name is what selects the command: lower-case letters, digits, '-',
	// '_', and ':', starting with a letter.
	Name    string
	Summary string
	// Usage is the synopsis after the program name, such as
	// "seed-demo [--reset] <count>". Default: Name.
	Usage string
	// Flags defines the command's flags on its FlagSet.
	Flags func(fs *flag.FlagSet)
	// Hidden commands run but are left out of help.
	Hidden bool
	// BuiltIn marks a command that the framework provides rather than the
	// app.
	BuiltIn bool
	Run     func(ctx context.Context, c *Context) error
}

// Commander is a type that provides a Command.
type Commander interface {
	Command() Command
}

// Context is what a running command gets: its parsed flags, its positional
// arguments, and its standard streams.
type Context struct {
	Name   string
	Flags  *flag.FlagSet
	Args   []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// NArg is the number of positional arguments.
func (c *Context) NArg() int { return len(c.Args) }

// Arg returns positional argument i, or "" when there is none.
func (c *Context) Arg(i int) string {
	if i < 0 || i >= len(c.Args) {
		return ""
	}
	return c.Args[i]
}

// IsSet reports whether the flag was given on the command line.
func (c *Context) IsSet(name string) bool {
	c.lookup(name)
	set := false
	c.Flags.Visit(func(f *flag.Flag) { set = set || f.Name == name })
	return set
}

// String returns a string flag's value.
func (c *Context) String(name string) string { return get[string](c, name) }

// Bool returns a bool flag's value.
func (c *Context) Bool(name string) bool { return get[bool](c, name) }

// Int returns an int flag's value.
func (c *Context) Int(name string) int { return get[int](c, name) }

// Duration returns a duration flag's value.
func (c *Context) Duration(name string) time.Duration { return get[time.Duration](c, name) }

func (c *Context) lookup(name string) *flag.Flag {
	var f *flag.Flag
	if c.Flags != nil {
		f = c.Flags.Lookup(name)
	}
	if f == nil {
		panic(fmt.Sprintf("cli: command %q has no flag %q", c.Name, name))
	}
	return f
}

func get[T any](c *Context, name string) T {
	f := c.lookup(name)
	g, ok := f.Value.(flag.Getter)
	if !ok {
		panic(fmt.Sprintf("cli: flag %q of command %q has no Get method", name, c.Name))
	}
	v, ok := g.Get().(T)
	if !ok {
		var zero T
		panic(fmt.Sprintf("cli: flag %q of command %q is %T, not %T", name, c.Name, g.Get(), zero))
	}
	return v
}

// Manifest describes a Runner's commands. It is what ManifestFlag prints.
type Manifest struct {
	Program string `json:"program"`
	Summary string `json:"summary,omitempty"`
	// Default is the command that runs when no command is named.
	Default  string        `json:"default,omitempty"`
	Commands []CommandSpec `json:"commands"`
}

// CommandSpec describes one command.
type CommandSpec struct {
	Name    string     `json:"name"`
	Summary string     `json:"summary,omitempty"`
	Usage   string     `json:"usage"`
	Flags   []FlagSpec `json:"flags"`
	BuiltIn bool       `json:"builtin"`
	Hidden  bool       `json:"hidden,omitempty"`
}

// FlagSpec describes one flag.
type FlagSpec struct {
	Name    string `json:"name"`
	Usage   string `json:"usage,omitempty"`
	Default string `json:"default,omitempty"`
	// Type is bool, string, int, int64, uint, uint64, float64, duration, or
	// value for any other flag.Value.
	Type string `json:"type"`
}

// ErrUsage is wrapped by the errors Run returns for a bad command line,
// after it has printed what was wrong.
var ErrUsage = errors.New("usage")

// ExitError ends a command with a specific exit code.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err == nil {
		return fmt.Sprintf("exit status %d", e.Code)
	}
	return e.Err.Error()
}

func (e *ExitError) Unwrap() error { return e.Err }

// Exit returns an error that makes Main exit with code and print nothing.
func Exit(code int) error { return &ExitError{Code: code} }

// ExitCode maps an error from Run to a process exit code: 0 for nil, 2 for
// ErrUsage, the code of an ExitError, and 1 otherwise.
func ExitCode(err error) int {
	var ee *ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.Code
	case errors.Is(err, ErrUsage):
		return 2
	}
	return 1
}

var nameRE = regexp.MustCompile(`^[a-z][a-z0-9_:-]*$`)

// Runner dispatches a command line to its commands. The zero value is ready
// to use; nil streams are the process's own.
type Runner struct {
	// Program is the name shown in help.
	Program string
	Summary string
	// Default runs when the command line is empty or starts with a flag,
	// with the whole command line as its arguments. Empty: print help.
	Default string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer

	commands []Command
}

// Add registers commands. A command with the name of one already added
// replaces it in place. Add panics on a name that is invalid or "help",
// or a command without Run.
func (r *Runner) Add(cmds ...Command) {
	for _, c := range cmds {
		if !nameRE.MatchString(c.Name) || c.Name == "help" {
			panic(fmt.Sprintf("cli: invalid command name %q", c.Name))
		}
		if c.Run == nil {
			panic(fmt.Sprintf("cli: command %q has no Run", c.Name))
		}
		if i := slices.IndexFunc(r.commands, func(x Command) bool { return x.Name == c.Name }); i >= 0 {
			r.commands[i] = c
		} else {
			r.commands = append(r.commands, c)
		}
	}
}

// Commands returns the registered commands in the order they were added.
func (r *Runner) Commands() []Command { return slices.Clone(r.commands) }

// Lookup finds a command by name.
func (r *Runner) Lookup(name string) (Command, bool) {
	i := slices.IndexFunc(r.commands, func(c Command) bool { return c.Name == name })
	if i < 0 {
		return Command{}, false
	}
	return r.commands[i], true
}

// Manifest describes every registered command, hidden ones included.
func (r *Runner) Manifest() Manifest {
	m := Manifest{Program: r.Program, Summary: r.Summary, Default: r.Default, Commands: make([]CommandSpec, 0, len(r.commands))}
	for _, c := range r.commands {
		m.Commands = append(m.Commands, Spec(c))
	}
	return m
}

// Spec describes c.
func Spec(c Command) CommandSpec {
	s := CommandSpec{Name: c.Name, Summary: c.Summary, Usage: usageOf(c), BuiltIn: c.BuiltIn, Hidden: c.Hidden, Flags: []FlagSpec{}}
	fs := flagSet(c, io.Discard)
	fs.VisitAll(func(f *flag.Flag) {
		s.Flags = append(s.Flags, FlagSpec{Name: f.Name, Usage: f.Usage, Default: f.DefValue, Type: flagType(f)})
	})
	return s
}

func usageOf(c Command) string {
	if c.Usage != "" {
		return c.Usage
	}
	return c.Name
}

func flagType(f *flag.Flag) string {
	if b, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && b.IsBoolFlag() {
		return "bool"
	}
	g, ok := f.Value.(flag.Getter)
	if !ok {
		return "value"
	}
	switch g.Get().(type) {
	case string:
		return "string"
	case int:
		return "int"
	case int64:
		return "int64"
	case uint:
		return "uint"
	case uint64:
		return "uint64"
	case float64:
		return "float64"
	case time.Duration:
		return "duration"
	}
	return "value"
}

func flagSet(c Command, out io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(c.Name, flag.ContinueOnError)
	fs.SetOutput(out)
	if c.Flags != nil {
		c.Flags(fs)
	}
	return fs
}

func (r *Runner) streams() (io.Reader, io.Writer, io.Writer) {
	in, out, errOut := r.Stdin, r.Stdout, r.Stderr
	if in == nil {
		in = os.Stdin
	}
	if out == nil {
		out = os.Stdout
	}
	if errOut == nil {
		errOut = os.Stderr
	}
	return in, out, errOut
}

// Run runs the command that args name. Besides the registered commands it
// answers help, -h, --help, help <command>, and ManifestFlag.
func (r *Runner) Run(ctx context.Context, args []string) error {
	in, out, errOut := r.streams()
	if len(args) == 0 || (strings.HasPrefix(args[0], "-") && !isHelp(args[0]) && args[0] != ManifestFlag) {
		if r.Default == "" {
			r.Help(errOut)
			return fmt.Errorf("%w: no command", ErrUsage)
		}
		args = append([]string{r.Default}, args...)
	}
	switch name := args[0]; {
	case name == ManifestFlag:
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(r.Manifest())
	case isHelp(name) || name == "help":
		if len(args) > 1 && !strings.HasPrefix(args[1], "-") {
			c, ok := r.Lookup(args[1])
			if !ok {
				fmt.Fprintf(errOut, "%s: unknown command %q\n", r.Program, args[1])
				return fmt.Errorf("%w: unknown command %q", ErrUsage, args[1])
			}
			r.commandHelp(out, c)
			return nil
		}
		r.Help(out)
		return nil
	}
	c, ok := r.Lookup(args[0])
	if !ok {
		fmt.Fprintf(errOut, "%s: unknown command %q\n\n", r.Program, args[0])
		r.Help(errOut)
		return fmt.Errorf("%w: unknown command %q", ErrUsage, args[0])
	}
	fs := flagSet(c, errOut)
	fs.Usage = func() { r.commandHelp(errOut, c) }
	pos, err := parse(fs, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUsage, err)
	}
	return c.Run(ctx, &Context{Name: c.Name, Flags: fs, Args: pos, Stdin: in, Stdout: out, Stderr: errOut})
}

// Main runs args, prints any error that Run has not already reported, and
// returns the exit code.
func (r *Runner) Main(ctx context.Context, args []string) int {
	err := r.Run(ctx, args)
	var ee *ExitError
	if err != nil && !errors.Is(err, ErrUsage) && !(errors.As(err, &ee) && ee.Err == nil) {
		_, _, errOut := r.streams()
		fmt.Fprintf(errOut, "%s: %v\n", r.Program, err)
	}
	return ExitCode(err)
}

func isHelp(arg string) bool { return arg == "-h" || arg == "--help" || arg == "-help" }

// parse parses flags wherever they appear among the positional arguments,
// up to a "--", after which everything is positional.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if consumed := len(args) - len(rest); consumed > 0 && args[consumed-1] == "--" {
			return append(pos, rest...), nil
		}
		if len(rest) == 0 {
			break
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
	return pos, nil
}

// Help prints the program's visible commands, built-in ones first. It is
// styled when w is a color terminal (see ColorEnabled).
func (r *Runner) Help(w io.Writer) {
	st := StyleFor(w)
	fmt.Fprintf(w, "%s %s <command> [flags] [args]\n", st.Bold("usage:"), r.Program)
	if r.Summary != "" {
		fmt.Fprintf(w, "\n%s\n", r.Summary)
	}
	for _, group := range []struct {
		title   string
		builtIn bool
	}{{"Built-in commands", true}, {"Commands", false}} {
		var rows [][]string
		for _, c := range r.commands {
			if c.BuiltIn != group.builtIn || c.Hidden {
				continue
			}
			name := st.Cyan(c.Name)
			if c.Name == r.Default {
				name += st.Dim(" (default)")
			}
			rows = append(rows, []string{name, c.Summary})
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(w, "\n%s\n", st.Bold(group.title+":"))
		Table(w, st, "  ", nil, rows)
	}
	fmt.Fprintf(w, "\n%s\n", st.Dim(fmt.Sprintf("Run '%s help <command>' for a command's flags.", r.Program)))
}

func (r *Runner) commandHelp(w io.Writer, c Command) {
	st := StyleFor(w)
	fmt.Fprintf(w, "%s %s %s\n", st.Bold("usage:"), r.Program, usageOf(c))
	if c.Summary != "" {
		fmt.Fprintf(w, "\n%s\n", c.Summary)
	}
	fs := flagSet(c, w)
	has := false
	fs.VisitAll(func(*flag.Flag) { has = true })
	if has {
		fmt.Fprintf(w, "\n%s\n", st.Bold("flags:"))
		fs.PrintDefaults()
	}
}
