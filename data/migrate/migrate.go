// Package migrate runs the external tools Fletch delegates to: Atlas for
// schema diffing and migration, and Bob's generators for typed query code.
// Nothing here is needed at app runtime or in tests; it exists so
// `fletch db` and `fletch gen` can call the tools with clear errors when they
// are not installed.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// ErrToolMissing is wrapped by the error returned when a tool is not on PATH.
var ErrToolMissing = errors.New("migrate: tool not found")

// Install tells how to get each tool.
var Install = map[string]string{
	"atlas":         "https://atlasgo.io/getting-started#installation (for example: curl -sSf https://atlasgo.sh | sh)",
	"bobgen-sqlite": "go install github.com/stephenafamo/bob/gen/bobgen-sqlite@latest",
	"bobgen-psql":   "go install github.com/stephenafamo/bob/gen/bobgen-psql@latest",
}

// Command is one tool invocation.
type Command struct {
	Tool   string
	Args   []string
	Dir    string
	Env    []string
	Stdout io.Writer
	Stderr io.Writer
}

// Runner locates and runs tools. The zero value uses the real PATH.
type Runner struct {
	// LookPath finds a tool; default exec.LookPath.
	LookPath func(string) (string, error)
	// Exec runs a resolved command; default runs it with os/exec.
	Exec func(ctx context.Context, path string, c Command) error
}

// Run resolves c.Tool and runs it.
func (r Runner) Run(ctx context.Context, c Command) error {
	look := r.LookPath
	if look == nil {
		look = exec.LookPath
	}
	p, err := look(c.Tool)
	if err != nil {
		hint := Install[c.Tool]
		if hint == "" {
			hint = "install it and make sure it is on PATH"
		}
		return fmt.Errorf("%w: %q is not on PATH; install it: %s", ErrToolMissing, c.Tool, hint)
	}
	run := r.Exec
	if run == nil {
		run = execCommand
	}
	if err := run(ctx, p, c); err != nil {
		return fmt.Errorf("migrate: %s %s: %w", c.Tool, strings.Join(c.Args, " "), err)
	}
	return nil
}

func execCommand(ctx context.Context, path string, c Command) error {
	cmd := exec.CommandContext(ctx, path, c.Args...)
	cmd.Dir = c.Dir
	cmd.Env = append(os.Environ(), c.Env...)
	cmd.Stdout, cmd.Stderr = c.Stdout, c.Stderr
	return cmd.Run()
}

// Options are the shared inputs of the helpers below.
type Options struct {
	Dir    string // working directory, usually the project root
	Env    []string
	Stdout io.Writer
	Stderr io.Writer
}

func (o Options) cmd(tool string, args ...string) Command {
	return Command{Tool: tool, Args: args, Dir: o.Dir, Env: o.Env, Stdout: o.Stdout, Stderr: o.Stderr}
}

// AtlasDiff runs `atlas migrate diff <name> --env <env>`, writing a new
// migration file from the difference between the schema source and the
// migration directory.
func (r Runner) AtlasDiff(ctx context.Context, name, env string, o Options) error {
	if name == "" || env == "" {
		return errors.New("migrate: AtlasDiff needs a migration name and an Atlas env")
	}
	return r.Run(ctx, o.cmd("atlas", "migrate", "diff", name, "--env", env))
}

// AtlasApply runs `atlas migrate apply --env <env>`.
func (r Runner) AtlasApply(ctx context.Context, env string, o Options) error {
	if env == "" {
		return errors.New("migrate: AtlasApply needs an Atlas env")
	}
	return r.Run(ctx, o.cmd("atlas", "migrate", "apply", "--env", env))
}

// BobGenSQLite runs bobgen-sqlite with the given config file.
func (r Runner) BobGenSQLite(ctx context.Context, config string, o Options) error {
	return r.bob(ctx, "bobgen-sqlite", config, o)
}

// BobGenPostgres runs bobgen-psql with the given config file.
func (r Runner) BobGenPostgres(ctx context.Context, config string, o Options) error {
	return r.bob(ctx, "bobgen-psql", config, o)
}

func (r Runner) bob(ctx context.Context, tool, config string, o Options) error {
	args := []string{}
	if config != "" {
		args = append(args, "-c", config)
	}
	return r.Run(ctx, o.cmd(tool, args...))
}
