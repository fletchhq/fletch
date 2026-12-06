package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/fletchhq/fletch/ax"
	"github.com/fletchhq/fletch/cli"
)

// fletchCommands are the top-level commands of the fletch CLI itself. An
// app command of the same name runs only through fletch app <name>.
var fletchCommands = []string{"new", "upgrade", "mod", "build", "export", "dev", "gen", "check", "db", "make", "test", "assets", "config", "credentials", "storage", "inspect", "ax", "state", "mcp", "lsp", "island", "docs", "tls", "dns", "link", "unlink", "sites", "proxy", "app", "run", "help", "version"}

var errNoApp = &ax.ToolError{
	Code:    "no_app",
	Message: "no app here: the working directory has no go.mod that requires github.com/fletchhq/fletch with a main package",
	Hint:    "run fletch in the app's root, or create one with fletch new <name>",
}

func notCLIAppError(pkg string) *ax.ToolError {
	return &ax.ToolError{
		Code:    "app_has_no_commands",
		Message: "the main package " + pkg + " does not run App.Main or App.RunCLI, so it has no command line for fletch to proxy",
		Hint:    "end main with app.Main(context.Background()); fletch app <args> still runs the binary as is",
	}
}

// cachedManifest is .fletch/bin/app.commands.json: the app's command
// manifest and the key of the binary that printed it.
type cachedManifest struct {
	Key      string       `json:"key"`
	Manifest cli.Manifest `json:"manifest"`
}

// appManifest builds the app when its sources changed and returns the
// binary and its command manifest. The manifest is cached next to the
// binary under the binary's key, so the app runs only after a rebuild.
func appManifest(ctx context.Context, stderr io.Writer) (string, *cli.Manifest, error) {
	src, pkg, err := detectApp()
	if err != nil {
		return "", nil, err
	}
	switch src {
	case noApp:
		return "", nil, errNoApp
	case cliApp:
	default:
		return "", nil, notCLIAppError(pkg)
	}
	bin, err := ensureAppBinary(ctx, stderr, pkg)
	if err != nil {
		return "", nil, err
	}
	key, err := os.ReadFile(bin + ".key")
	if err != nil {
		return "", nil, err
	}
	cacheFile := bin + ".commands.json"
	var c cachedManifest
	if b, err := os.ReadFile(cacheFile); err == nil && json.Unmarshal(b, &c) == nil && c.Key == string(key) {
		return bin, &c.Manifest, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, cli.ManifestFlag, "--json")
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", nil, fmt.Errorf("%s %s: %v\n%s", bin, cli.ManifestFlag, err, errOut.Bytes())
	}
	c = cachedManifest{Key: string(key)}
	if err := json.Unmarshal(out.Bytes(), &c.Manifest); err != nil {
		return "", nil, fmt.Errorf("%s %s printed no command manifest: %v", bin, cli.ManifestFlag, err)
	}
	b, err := json.Marshal(c)
	if err != nil {
		return "", nil, err
	}
	return bin, &c.Manifest, os.WriteFile(cacheFile, b, 0o644)
}

// helpCmd prints the usage and, inside an app that runs App.Main or
// App.RunCLI, its commands.
func helpCmd(ctx context.Context, stdout, stderr io.Writer) int {
	printUsage(stdout)
	src, pkg, err := detectApp()
	if err != nil || src != cliApp {
		return 0
	}
	_, m, err := appManifest(ctx, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "\nfletch: app commands of %s unavailable: %v\n", pkg, err)
		return 0
	}
	printAppCommands(stdout, m)
	return 0
}

func printAppCommands(w io.Writer, m *cli.Manifest) {
	st := cli.StyleFor(w)
	fmt.Fprintf(w, "\n%s\n", st.Bold("App commands (fletch <command>, or fletch app <command> [args...]):"))
	var rows [][]string
	for _, c := range m.Commands {
		if c.Hidden {
			continue
		}
		var notes []string
		if c.Name == m.Default {
			notes = append(notes, "default")
		}
		if slices.Contains(fletchCommands, c.Name) {
			notes = append(notes, "shadowed by fletch "+c.Name+"; run fletch app "+c.Name)
		}
		summary := c.Summary
		if len(notes) > 0 {
			summary += st.Dim(" (" + strings.Join(notes, "; ") + ")")
		}
		rows = append(rows, []string{st.Cyan(c.Name), summary})
	}
	cli.Table(w, st, "  ", nil, rows)
}

// proxyApp runs an unknown top-level command as an app command. handled is
// false when the working directory holds no app with a command line.
func proxyApp(ctx context.Context, args []string, stdout, stderr io.Writer) (code int, handled bool) {
	src, _, err := detectApp()
	if err != nil || src != cliApp {
		return 0, false
	}
	bin, m, err := appManifest(ctx, stderr)
	if err != nil {
		fmt.Fprintln(stderr, "fletch:", err)
		return 1, true
	}
	if !slices.ContainsFunc(m.Commands, func(c cli.CommandSpec) bool { return c.Name == args[0] }) {
		fmt.Fprintf(stderr, "fletch: unknown command %q\n%s\n", args[0], unknownHint)
		printAppCommands(stderr, m)
		return 2, true
	}
	return execApp(bin, args, stdout, stderr), true
}

// appCmd is fletch app|run <args...>: run the app binary with args, even
// when the first one names a fletch command.
func appCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	src, pkg, err := detectApp()
	if err == nil && src == noApp {
		err = errNoApp
	}
	if err != nil {
		fmt.Fprintln(stderr, "fletch app:", err)
		return 1
	}
	bin, err := ensureAppBinary(ctx, stderr, pkg)
	if err != nil {
		fmt.Fprintln(stderr, "fletch app:", err)
		return 1
	}
	return execApp(bin, args, stdout, stderr)
}

// execApp runs bin with the terminal's stdin, relays SIGINT and SIGTERM to
// it, and returns its exit code.
func execApp(bin string, args []string, stdout, stderr io.Writer) int {
	cmd := exec.Command(bin, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, stdout, stderr
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		fmt.Fprintln(stderr, "fletch:", err)
		return 1
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	for {
		select {
		case s := <-sigs:
			_ = cmd.Process.Signal(s)
		case err := <-waited:
			var ee *exec.ExitError
			switch {
			case err == nil:
				return 0
			case errors.As(err, &ee) && ee.ExitCode() >= 0:
				return ee.ExitCode()
			}
			fmt.Fprintln(stderr, "fletch:", err)
			return 1
		}
	}
}
